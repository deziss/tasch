package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
)

const (
	// maxTokenBytes bounds the work an unauthenticated caller can cause. An Entra token with its
	// maximum of 200 groups is about 12 KiB.
	maxTokenBytes    = 64 << 10
	maxResponseBytes = 1 << 20

	// keysFresh is how long signing keys are used before they are fetched again, and so how long a
	// key the provider has withdrawn is still accepted.
	keysFresh = time.Hour
	// keysStale is how long they are used while the provider cannot be reached.
	keysStale = 24 * time.Hour
	// fetchEvery is the least time between two fetches, so that forged tokens cannot be used to
	// flood the provider.
	fetchEvery = 10 * time.Second
	// staleWait is how long a request waits for new keys when the old ones would still do.
	staleWait = 2 * time.Second

	defaultClockSkew = time.Minute
	maxClockSkew     = 5 * time.Minute
	defaultMaxAge    = 24 * time.Hour
)

var (
	// ErrInvalidToken covers every token that is not a genuine, current ID token for this cluster.
	ErrInvalidToken = errors.New("invalid ID token")
	// ErrExpired means the token was genuine. Signing in again or refreshing helps.
	ErrExpired = errors.New("the sign-in has expired")
	// ErrUnavailable means the token could not be checked because the provider's keys are missing.
	ErrUnavailable = errors.New("the identity provider cannot be reached")
)

// asymmetric lists the accepted signing algorithms. "none" and the HMAC family are missing for good:
// with HMAC the provider's public key would be the secret.
var asymmetric = []string{
	"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA",
}

// NewHTTPClient returns a client that also trusts the CA certificates in caPEM, for a provider with a
// certificate from a private CA.
func NewHTTPClient(caPEM []byte) (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("the identity provider's CA file contains no certificate")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: tr}, nil
}

// harden copies a client and adds a timeout, a size limit, and a refusal to follow redirects: a
// followed redirect could carry a code or refresh token to another host.
func harden(base *http.Client) *http.Client {
	hc := http.Client{}
	if base != nil {
		hc = *base
	}
	if hc.Timeout == 0 {
		hc.Timeout = 10 * time.Second
	}
	if hc.Transport == nil {
		hc.Transport = http.DefaultTransport
	}
	hc.Transport = limited{hc.Transport}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("the identity provider answered with a redirect, which is not followed")
	}
	return &hc
}

type limited struct{ next http.RoundTripper }

func (l limited) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := l.next.RoundTrip(r)
	if err == nil {
		resp.Body = http.MaxBytesReader(nil, resp.Body, maxResponseBytes)
	}
	return resp, err
}

// metadata is the part of the provider's discovery document that is used.
type metadata struct {
	AuthURL       string   `json:"authorization_endpoint"`
	TokenURL      string   `json:"token_endpoint"`
	DeviceAuthURL string   `json:"device_authorization_endpoint"`
	JWKSURL       string   `json:"jwks_uri"`
	Scopes        []string `json:"scopes_supported"`
	AuthMethods   []string `json:"token_endpoint_auth_methods_supported"`
	SendsIssuer   bool     `json:"authorization_response_iss_parameter_supported"`
}

// provider holds what is known about the identity provider: its endpoints and signing keys.
//
// go-oidc's own key set is not used because it keeps a key the provider has withdrawn until a token
// with an unknown one arrives, and contacts the provider for every forged token.
type provider struct {
	issuer string
	hc     *http.Client
	now    func() time.Time
	algs   []string
	skew   time.Duration
	maxAge time.Duration

	mu       sync.Mutex
	meta     *metadata
	keys     []crypto.PublicKey
	fetched  time.Time // last success
	tried    time.Time // last attempt
	err      error     // its outcome
	inflight chan struct{}
}

func newProvider(issuer string, hc *http.Client, now func() time.Time) (*provider, error) {
	if err := requireHTTPS(issuer); err != nil {
		return nil, fmt.Errorf("issuer: %w", err)
	}
	if strings.Contains(issuer, "login.microsoftonline.com/common") ||
		strings.Contains(issuer, "login.microsoftonline.com/organizations") {
		return nil, errors.New("issuer: use the address of your own Entra tenant; this one accepts every organisation")
	}
	if now == nil {
		now = time.Now
	}
	return &provider{
		issuer: issuer, hc: harden(hc), now: now,
		algs: asymmetric, skew: defaultClockSkew, maxAge: defaultMaxAge,
	}, nil
}

func requireHTTPS(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
		return fmt.Errorf("%q is not an https address", raw)
	}
	return nil
}

// refresh fetches the discovery document if needed and the signing keys. Callers share one fetch.
// Within fetchEvery of the last attempt it returns that attempt's outcome instead.
func (p *provider) refresh(ctx context.Context, wait time.Duration) error {
	p.mu.Lock()
	if p.inflight == nil {
		if since := p.now().Sub(p.tried); !p.tried.IsZero() && since >= 0 && since < fetchEvery {
			defer p.mu.Unlock()
			return p.err
		}
		p.tried = p.now()
		p.inflight = make(chan struct{})
		// Detached from ctx: one caller giving up must not fail the others. hc has a timeout.
		go p.fetch(p.inflight, p.meta, p.err != nil)
	}
	done := p.inflight
	p.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.err
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errors.New("timed out")
	}
}

func (p *provider) fetch(done chan struct{}, meta *metadata, rediscover bool) {
	var err error
	if meta == nil || rediscover {
		var found *metadata
		if found, err = p.discover(); err == nil {
			meta = found
		}
	}
	var keys []crypto.PublicKey
	if meta != nil {
		keys, err = p.fetchKeys(meta.JWKSURL)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.meta, p.err, p.inflight = meta, err, nil
	if err == nil {
		p.keys, p.fetched = keys, p.now()
	}
	close(done)
}

func (p *provider) discover() (*metadata, error) {
	found, err := gooidc.NewProvider(gooidc.ClientContext(context.Background(), p.hc), p.issuer)
	if err != nil {
		return nil, err
	}
	var m metadata
	if err := found.Claims(&m); err != nil {
		return nil, err
	}
	for name, u := range map[string]string{
		"authorization_endpoint": m.AuthURL, "token_endpoint": m.TokenURL, "jwks_uri": m.JWKSURL,
		"device_authorization_endpoint": m.DeviceAuthURL,
	} {
		if u == "" && name == "device_authorization_endpoint" {
			continue
		}
		if err := requireHTTPS(u); err != nil {
			return nil, fmt.Errorf("the provider's %s: %w", name, err)
		}
	}
	return &m, nil
}

func (p *provider) fetchKeys(from string) ([]crypto.PublicKey, error) {
	resp, err := p.hc.Get(from)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // read only
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching the signing keys: %s", resp.Status)
	}
	return parseKeys(body)
}

// parseKeys returns the usable public keys of a key set. Others are skipped: providers also publish
// encryption keys and kinds this program does not know.
func parseKeys(body []byte) ([]crypto.PublicKey, error) {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("decoding the signing keys: %w", err)
	}
	var keys []crypto.PublicKey
	for _, raw := range set.Keys {
		var k jose.JSONWebKey
		if json.Unmarshal(raw, &k) != nil || (k.Use != "" && k.Use != "sig") {
			continue
		}
		switch pub := k.Key.(type) {
		case *rsa.PublicKey:
			if pub.N.BitLen() >= 2048 {
				keys = append(keys, pub)
			}
		case *ecdsa.PublicKey, ed25519.PublicKey:
			keys = append(keys, pub)
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("the provider published no usable signing key")
	}
	return keys, nil
}

func (p *provider) snapshot() (keys []crypto.PublicKey, age time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keys, p.now().Sub(p.fetched)
}

// endpoints returns the discovery document, fetching it on first use.
func (p *provider) endpoints(ctx context.Context) (*metadata, error) {
	p.mu.Lock()
	meta := p.meta
	p.mu.Unlock()
	if meta != nil {
		return meta, nil
	}
	err := p.refresh(ctx, p.hc.Timeout)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.meta == nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return p.meta, nil
}

// signatures is the key set for one token. It remembers whether the keys were missing, which go-oidc
// does not pass on and which must not be reported as a bad token.
type signatures struct {
	p           *provider
	unavailable error
}

func (s *signatures) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	keys, age := s.p.snapshot()
	refreshed := false
	if len(keys) == 0 || age >= keysFresh || age < 0 {
		wait := staleWait
		if len(keys) == 0 || age >= keysStale {
			wait = s.p.hc.Timeout
		}
		err := s.p.refresh(ctx, wait)
		refreshed = err == nil
		keys, age = s.p.snapshot()
		if len(keys) == 0 || age >= keysStale {
			if err == nil {
				err = errors.New("the signing keys are out of date")
			}
			s.unavailable = err
			return nil, err
		}
	}
	payload, err := (&gooidc.StaticKeySet{PublicKeys: keys}).VerifySignature(ctx, jwt)
	if err == nil || refreshed {
		return payload, err
	}
	// Perhaps the provider has a new key.
	if s.p.refresh(ctx, s.p.hc.Timeout) != nil {
		return nil, err
	}
	keys, _ = s.p.snapshot()
	return (&gooidc.StaticKeySet{PublicKeys: keys}).VerifySignature(ctx, jwt)
}

// checked is an ID token that passed every check but those on who its holder is.
type checked struct {
	*gooidc.IDToken
	claims  map[string]any
	expires time.Time
}

// check verifies that raw is an ID token from this provider for one of clientIDs, and current.
func (p *provider) check(ctx context.Context, raw string, clientIDs []string) (*checked, error) {
	invalid := func(format string, args ...any) (*checked, error) {
		return nil, fmt.Errorf("%w: %s", ErrInvalidToken, fmt.Sprintf(format, args...))
	}
	if len(raw) > maxTokenBytes {
		return invalid("longer than %d bytes", maxTokenBytes)
	}
	// An access or logout token can have the same issuer, audience and key. Its type tells it apart.
	head, _, _ := strings.Cut(raw, ".")
	var header struct {
		Type string `json:"typ"`
	}
	if b, err := base64.RawURLEncoding.DecodeString(head); err != nil || json.Unmarshal(b, &header) != nil {
		return invalid("not a signed token")
	}
	if header.Type != "" && !strings.EqualFold(header.Type, "JWT") {
		return invalid("type %q is not an ID token", header.Type)
	}

	sigs := &signatures{p: p}
	// Audience and times are checked below: there may be two client IDs, and go-oidc allows no clock
	// skew for the expiry.
	tok, err := gooidc.NewVerifier(p.issuer, sigs, &gooidc.Config{
		SupportedSigningAlgs: p.algs, SkipClientIDCheck: true, SkipExpiryCheck: true,
	}).Verify(ctx, raw)
	if sigs.unavailable != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, sigs.unavailable)
	}
	if err != nil {
		return invalid("%v", err)
	}
	c := &checked{IDToken: tok}
	if err := tok.Claims(&c.claims); err != nil {
		return invalid("%v", err)
	}

	known := func(id string) bool { return slices.Contains(clientIDs, id) }
	if !slices.ContainsFunc(tok.Audience, known) {
		return invalid("issued for %q, not for this cluster", tok.Audience)
	}
	// azp names the client the token was issued to. Another client's token may list this one as an
	// extra audience; its holder did not sign in to Tasch.
	azp, hasAZP := c.claims["azp"]
	if name, _ := azp.(string); (hasAZP || len(tok.Audience) > 1) && !known(name) {
		return invalid("issued to another client (azp %q)", name)
	}
	if kind, ok := c.claims["typ"].(string); ok && !strings.EqualFold(kind, "ID") {
		return invalid("a %q token is not an ID token", kind) // how Keycloak marks its access tokens
	}
	if _, ok := c.claims["events"]; ok {
		return invalid("a logout token is not an ID token")
	}
	if tok.Subject == "" {
		return invalid("no subject")
	}

	now := p.now()
	c.expires = tok.Expiry
	if limit := tok.IssuedAt.Add(p.maxAge); limit.Before(c.expires) {
		c.expires = limit
	}
	if tok.IssuedAt.Unix() <= 0 || tok.IssuedAt.After(now.Add(p.skew)) {
		return invalid("issued in the future, or without a time; check the clocks")
	}
	if nbf, ok := c.claims["nbf"]; ok {
		if t, isNumber := nbf.(float64); !isNumber || t > float64(now.Add(p.skew).Unix()) {
			return invalid("not valid yet; check the clocks")
		}
	}
	if !now.Before(c.expires.Add(p.skew)) {
		return nil, ErrExpired
	}
	return c, nil
}
