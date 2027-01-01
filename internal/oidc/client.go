package oidc

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/oauth2"
)

const (
	issuerGoogle  = "https://accounts.google.com"
	callbackPath  = "/callback"
	offlineAccess = "offline_access"
)

var (
	// ErrLoginRequired means there is no usable sign-in; the person has to run `tasch login`.
	ErrLoginRequired = errors.New("you are not signed in, or your sign-in has ended; run `tasch login`")
	// ErrNoDeviceFlow means the provider does not offer sign-in from another device.
	ErrNoDeviceFlow = errors.New("the identity provider does not offer sign-in with a code; sign in on a machine with a browser")
)

// ClientConfig configures sign-in on a person's machine.
type ClientConfig struct {
	Issuer   string
	ClientID string
	// ClientSecret is only for providers that insist on one for desktop applications, as Google
	// does. Everyone who can sign in can read it.
	ClientSecret string
	// Scopes are requested besides openid, profile, email and, where offered, offline_access.
	Scopes []string
	// RedirectHost is "127.0.0.1" by default. "localhost" is for providers that accept nothing else.
	RedirectHost string
	// RedirectPort is for providers that compare the port; 0 picks a free one.
	RedirectPort int

	HTTPClient *http.Client
	Now        func() time.Time
}

// Client signs a person in and keeps them signed in.
type Client struct {
	cfg ClientConfig
	p   *provider
}

// Session is a completed sign-in. Both tokens are credentials.
type Session struct {
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"client_id"`
	Subject      string    `json:"subject"`
	IDToken      string    `json:"id_token"` // the bearer value for the master
	RefreshToken string    `json:"refresh_token,omitempty"`
	Expires      time.Time `json:"expires"`
}

// NewClient checks the configuration. It does not contact the provider.
func NewClient(cfg ClientConfig) (*Client, error) {
	p, err := newProvider(cfg.Issuer, cfg.HTTPClient, cfg.Now)
	if err != nil {
		return nil, err
	}
	if cfg.ClientID == "" {
		return nil, errors.New("a client ID is required")
	}
	if cfg.RedirectHost == "" {
		cfg.RedirectHost = "127.0.0.1"
	}
	if cfg.RedirectHost != "127.0.0.1" && cfg.RedirectHost != "localhost" {
		return nil, errors.New("the redirect host must be 127.0.0.1 or localhost, so that the sign-in stays on this machine")
	}
	if cfg.RedirectPort < 0 || cfg.RedirectPort > 65535 {
		return nil, fmt.Errorf("invalid redirect port %d", cfg.RedirectPort)
	}
	return &Client{cfg: cfg, p: p}, nil
}

func (c *Client) oauth(m *metadata, redirect string) *oauth2.Config {
	scopes := []string{"openid", "profile", "email"}
	if slices.Contains(m.Scopes, offlineAccess) { // Google refuses a request with a scope it does not know
		scopes = append(scopes, offlineAccess)
	}
	for _, s := range c.cfg.Scopes {
		if !slices.Contains(scopes, s) {
			scopes = append(scopes, s)
		}
	}
	// Fixed rather than detected: detection sends a one-time code twice, which some providers treat
	// as theft. The standard's default for a client with a secret is the header.
	style := oauth2.AuthStyleInParams
	if c.cfg.ClientSecret != "" && !slices.Contains(m.AuthMethods, "client_secret_post") {
		style = oauth2.AuthStyleInHeader
	}
	return &oauth2.Config{
		ClientID: c.cfg.ClientID, ClientSecret: c.cfg.ClientSecret, RedirectURL: redirect, Scopes: scopes,
		Endpoint: oauth2.Endpoint{
			AuthURL: m.AuthURL, TokenURL: m.TokenURL, DeviceAuthURL: m.DeviceAuthURL, AuthStyle: style,
		},
	}
}

func (c *Client) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, c.p.hc)
}

// LoginBrowser signs in through a browser on this machine, with an authorization code and PKCE. open
// shows the address to the person and starts the browser; if it fails, the sign-in ends. Give ctx a
// deadline, because the person may never finish.
func (c *Client) LoginBrowser(ctx context.Context, open func(address string) error) (*Session, error) {
	meta, err := c.p.endpoints(ctx)
	if err != nil {
		return nil, err
	}
	listeners, err := listenLoopback(c.cfg.RedirectHost, c.cfg.RedirectPort)
	if err != nil {
		return nil, fmt.Errorf("cannot receive the sign-in on this machine: %w", err)
	}
	port := listeners[0].Addr().(*net.TCPAddr).Port
	host := net.JoinHostPort(c.cfg.RedirectHost, strconv.Itoa(port))

	// state ties the answer to this request, nonce ties the token to it, and the PKCE verifier makes
	// a stolen code worthless.
	state, nonce, pkce := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	cb := &callback{host: host, state: state, issuer: c.cfg.Issuer, needIssuer: meta.SendsIssuer, result: make(chan answer, 1)}
	srv := &http.Server{Handler: cb, ReadHeaderTimeout: 5 * time.Second, MaxHeaderBytes: 64 << 10}
	srv.SetKeepAlivesEnabled(false)
	for _, l := range listeners {
		go srv.Serve(l) //nolint:errcheck // ends with the server
	}
	defer func() {
		// Lets the closing page reach the browser.
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if srv.Shutdown(stop) != nil {
			_ = srv.Close()
		}
	}()

	conf := c.oauth(meta, "http://"+host+callbackPath)
	opts := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("nonce", nonce), oauth2.S256ChallengeOption(pkce)}
	if c.cfg.Issuer == issuerGoogle { // its own way to ask for a refresh token
		opts = append(opts, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent"))
	}
	if err := open(conf.AuthCodeURL(state, opts...)); err != nil {
		return nil, err
	}

	var got answer
	select {
	case got = <-cb.result:
	case <-ctx.Done():
		return nil, fmt.Errorf("the sign-in was not completed: %w", ctx.Err())
	}
	if got.err != nil {
		return nil, got.err
	}
	tok, err := conf.Exchange(c.context(ctx), got.code, oauth2.VerifierOption(pkce))
	if err != nil {
		return nil, tokenError(err)
	}
	return c.finish(ctx, tok, nonce)
}

// DevicePrompt is what to show a person who signs in from another device.
type DevicePrompt struct {
	Code string
	URL  string
	// URLWithCode saves typing the code. It may be empty.
	URLWithCode string
	Expires     time.Time
}

// LoginDevice signs in on a machine without a browser: show tells the person which address to open
// elsewhere and which code to enter, and LoginDevice waits until they have.
//
// This flow has no nonce and cannot tell who entered the code. Somebody who talks a person into
// entering a code is signed in as them, so providers let administrators switch it off.
func (c *Client) LoginDevice(ctx context.Context, show func(DevicePrompt)) (*Session, error) {
	meta, err := c.p.endpoints(ctx)
	if err != nil {
		return nil, err
	}
	if meta.DeviceAuthURL == "" {
		return nil, ErrNoDeviceFlow
	}
	conf, pkce := c.oauth(meta, ""), oauth2.GenerateVerifier()
	auth, err := conf.DeviceAuth(c.context(ctx), oauth2.S256ChallengeOption(pkce))
	if err != nil {
		return nil, tokenError(err)
	}
	if err := requireHTTPS(auth.VerificationURI); err != nil || auth.DeviceCode == "" || !printable(auth.UserCode) || !printable(auth.VerificationURI) {
		return nil, errors.New("the identity provider sent an unusable sign-in code")
	}
	prompt := DevicePrompt{Code: auth.UserCode, URL: auth.VerificationURI, Expires: auth.Expiry}
	if requireHTTPS(auth.VerificationURIComplete) == nil && printable(auth.VerificationURIComplete) {
		prompt.URLWithCode = auth.VerificationURIComplete
	}
	show(prompt)
	tok, err := conf.DeviceAccessToken(c.context(ctx), auth, oauth2.VerifierOption(pkce))
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, errors.New("the sign-in code expired before it was used; run `tasch login` again")
		}
		return nil, tokenError(err)
	}
	return c.finish(ctx, tok, "")
}

// Refresh exchanges the refresh token for a new session. Providers may allow each refresh token only
// once, so callers use Sessions.Fresh, which stops two commands from doing this at the same time.
func (c *Client) Refresh(ctx context.Context, old *Session) (*Session, error) {
	// A changed configuration must not send the old provider's credential to the new one.
	if old == nil || old.RefreshToken == "" || old.Issuer != c.cfg.Issuer || old.ClientID != c.cfg.ClientID {
		return nil, ErrLoginRequired
	}
	meta, err := c.p.endpoints(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := c.oauth(meta, "").TokenSource(c.context(ctx), &oauth2.Token{RefreshToken: old.RefreshToken}).Token()
	if err != nil {
		if re := (*oauth2.RetrieveError)(nil); errors.As(err, &re) && re.ErrorCode == "invalid_grant" {
			return nil, ErrLoginRequired
		}
		return nil, tokenError(err)
	}
	s, err := c.finish(ctx, tok, "")
	if err != nil {
		return nil, err
	}
	if s.Subject != old.Subject {
		return nil, errors.New("the identity provider returned a token for somebody else")
	}
	if s.RefreshToken == "" {
		s.RefreshToken = old.RefreshToken
	}
	return s, nil
}

// finish checks a token response. nonce is empty for flows that have none.
func (c *Client) finish(ctx context.Context, tok *oauth2.Token, nonce string) (*Session, error) {
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, errors.New("the identity provider sent no ID token; check that the application allows the openid scope")
	}
	id, err := c.p.check(ctx, raw, []string{c.cfg.ClientID})
	if err != nil {
		return nil, err
	}
	if nonce != "" && subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(nonce)) != 1 {
		return nil, fmt.Errorf("%w: it belongs to another sign-in", ErrInvalidToken)
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(tok.AccessToken) != nil {
		return nil, fmt.Errorf("%w: it does not match its access token", ErrInvalidToken)
	}
	return &Session{
		Issuer: c.cfg.Issuer, ClientID: c.cfg.ClientID, Subject: id.Subject,
		IDToken: raw, RefreshToken: tok.RefreshToken, Expires: id.expires,
	}, nil
}

// tokenError turns a provider's refusal into one printable line, without the response body.
func tokenError(err error) error {
	re := (*oauth2.RetrieveError)(nil)
	if !errors.As(err, &re) {
		return fmt.Errorf("signing in: %w", err)
	}
	if re.ErrorCode == "" {
		return fmt.Errorf("the identity provider refused the sign-in: %s", re.Response.Status)
	}
	return refusal(re.ErrorCode, re.ErrorDescription)
}

func refusal(code, description string) error {
	if description == "" {
		return fmt.Errorf("the identity provider refused the sign-in: %.100q", code)
	}
	return fmt.Errorf("the identity provider refused the sign-in: %.100q: %.500q", code, description)
}

func printable(s string) bool {
	return s != "" && len(s) <= 2048 && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) })
}

// listenLoopback opens the port on 127.0.0.1. For "localhost" it also takes the same port on ::1:
// the browser may choose either, and another user of this machine could be waiting on the free one.
func listenLoopback(host string, port int) ([]net.Listener, error) {
	hasV6 := false
	if host == "localhost" {
		if probe, err := net.Listen("tcp6", "[::1]:0"); err == nil {
			hasV6 = true
			_ = probe.Close()
		}
	}
	var last error
	for range 10 {
		v4, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			return nil, err
		}
		if !hasV6 {
			return []net.Listener{v4}, nil
		}
		v6, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(v4.Addr().(*net.TCPAddr).Port)))
		if err == nil {
			return []net.Listener{v4, v6}, nil
		}
		last = err
		_ = v4.Close()
	}
	return nil, last
}

type answer struct {
	code string
	err  error
}

// callback receives the provider's answer through the browser. Any page in that browser and any
// program on the machine can call it too, so a wrong call is refused and does not end the sign-in.
type callback struct {
	host, state, issuer string
	needIssuer          bool
	result              chan answer // holds one; the state is used up once it is full
}

func (c *callback) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	page := func(status int, text string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, "<!doctype html><title>Tasch</title><p>"+html.EscapeString(text)+"</p>")
	}

	if r.URL.Path != callbackPath {
		page(http.StatusNotFound, "Not found.")
		return
	}
	// The Host check stops a web page that points its own name at this address.
	q := r.URL.Query()
	if r.Method != http.MethodGet || r.Host != c.host || len(q["state"]) != 1 || len(q["code"]) > 1 ||
		subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(c.state)) != 1 {
		page(http.StatusBadRequest, "This is not the answer to the current sign-in.")
		return
	}
	// RFC 9207: an answer from another provider must not be taken for this one's.
	if iss := q.Get("iss"); (iss != "" || c.needIssuer) && iss != c.issuer {
		page(http.StatusBadRequest, "This answer comes from another identity provider.")
		return
	}
	var a answer
	switch {
	case q.Get("error") != "":
		a.err = refusal(q.Get("error"), q.Get("error_description"))
	case q.Get("code") == "":
		page(http.StatusBadRequest, "The answer contains no code.")
		return
	default:
		a.code = q.Get("code")
	}
	select {
	case c.result <- a:
	default:
		page(http.StatusBadRequest, "This sign-in has already been used.")
		return
	}
	if a.err != nil {
		page(http.StatusOK, "The sign-in was refused. The terminal shows why.")
		return
	}
	page(http.StatusOK, "You can close this window and return to the terminal.")
}
