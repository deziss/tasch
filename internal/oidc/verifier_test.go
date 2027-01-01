package oidc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/identity"
)

func rules() []Rule {
	return []Rule{
		{Group: "ml-team", Role: identity.RoleUser, Accounts: []string{"ml"}},
		{Group: "ops", Role: identity.RoleOperator, Accounts: []string{"*"}},
		{Group: "auditors", Role: identity.RoleViewer, Accounts: []string{"finance"}},
		{User: "u-boss", Role: identity.RoleAdmin, Accounts: []string{"*"}},
	}
}

func newTestVerifier(t *testing.T, f *fakeProvider, change func(*VerifierConfig)) *Verifier {
	t.Helper()
	cfg := VerifierConfig{Issuer: f.URL, ClientIDs: []string{"tasch", "tasch-device"}, Rules: rules(), HTTPClient: f.Client(), Now: f.now}
	if change != nil {
		change(&cfg)
	}
	v, err := NewVerifier(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerifyAccepts(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, nil)
	id, err := v.Verify(context.Background(), f.issue(nil))
	if err != nil {
		t.Fatal(err)
	}
	if id.Name != "u-1" || id.Subject != "u-1" || !id.Has(identity.RoleUser, "ml") || id.Has(identity.RoleViewer, "finance") {
		t.Errorf("identity = %+v", id)
	}
	if d := id.Expires.Sub(f.now()); d < 59*time.Minute || d > time.Hour {
		t.Errorf("expires in %v", d)
	}
	for name, c := range map[string]claims{
		"device client":       {"aud": "tasch-device"},
		"two audiences, ours": {"aud": []string{"tasch", "other"}, "azp": "tasch"},
		"clock a bit behind":  {"iat": f.now().Add(50 * time.Second).Unix(), "nbf": f.now().Add(50 * time.Second).Unix()},
		"just expired":        {"exp": f.now().Add(-50 * time.Second).Unix()},
		"a single group":      {"groups": "ml-team"},
	} {
		if _, err := v.Verify(context.Background(), f.issue(c)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVerifyRefusesForgeries(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, nil)
	good := f.issue(nil)
	parts := strings.Split(good, ".")
	body := f.claims(nil)
	none := func([]byte) []byte { return nil }
	admin := strings.Split(f.issue(claims{"sub": "u-boss"}), ".")

	for name, raw := range map[string]string{
		"empty":                    "",
		"garbage":                  "a.b.c",
		"alg none":                 sign(claims{"alg": "none"}, body, none),
		"alg None":                 sign(claims{"alg": "None"}, body, none),
		"no alg":                   sign(claims{}, body, none),
		"none, keeping signature":  b64([]byte(`{"alg":"none"}`)) + "." + parts[1] + "." + parts[2],
		"HMAC with the public key": sign(claims{"alg": "HS256", "kid": "k1"}, body, hs256(publicPEM("k1"))),
		"HMAC with the modulus":    sign(claims{"alg": "HS256", "kid": "k1"}, body, hs256(testKey("k1").N.Bytes())),
		"HMAC with published key":  sign(claims{"alg": "HS256", "kid": "shared"}, body, hs256([]byte("published by mistake"))),
		"signature removed":        parts[0] + "." + parts[1] + ".",
		"body of another token":    parts[0] + "." + admin[1] + "." + parts[2],
		"somebody else's key":      sign(claims{"alg": "RS256", "kid": "k1"}, body, rs256("attacker")),
		"encryption key":           sign(claims{"alg": "RS256", "kid": "enc"}, body, rs256("enc")),
		"key in the header": sign(claims{"alg": "RS256", "jwk": claims{
			"kty": "RSA", "n": b64(testKey("attacker").N.Bytes()), "e": "AQAB"}}, body, rs256("attacker")),
		"access token":               sign(claims{"alg": "RS256", "kid": "k1", "typ": "at+jwt"}, body, rs256("k1")),
		"logout token":               sign(claims{"alg": "RS256", "kid": "k1", "typ": "logout+jwt"}, body, rs256("k1")),
		"oversized":                  f.issue(claims{"padding": strings.Repeat("x", maxTokenBytes)}),
		"JSON serialised":            `{"payload":"` + parts[1] + `","protected":"` + parts[0] + `","signature":"` + parts[2] + `"}`,
		"wrong audience":             f.issue(claims{"aud": "other"}),
		"no audience":                f.issue(claims{"aud": nil}),
		"wrong issuer":               f.issue(claims{"iss": "https://evil.example"}),
		"issuer plus slash":          f.issue(claims{"iss": f.URL + "/"}),
		"no issuer":                  f.issue(claims{"iss": nil}),
		"other client's, listing us": f.issue(claims{"aud": []string{"other", "tasch"}, "azp": "other"}),
		"other client's, one aud":    f.issue(claims{"azp": "other"}),
		"two audiences, no azp":      f.issue(claims{"aud": []string{"other", "tasch"}}),
		"Keycloak access token":      f.issue(claims{"typ": "Bearer"}),
		"logout by events":           f.issue(claims{"events": claims{"http://schemas.openid.net/event/backchannel-logout": claims{}}}),
		"no subject":                 f.issue(claims{"sub": nil}),
		"from the future":            f.issue(claims{"iat": f.now().Add(2 * time.Minute).Unix()}),
		"no issue time":              f.issue(claims{"iat": nil}),
		"not yet valid":              f.issue(claims{"nbf": f.now().Add(2 * time.Minute).Unix()}),
		"odd nbf":                    f.issue(claims{"nbf": []int{1}}),
		"groups of a wrong type":     f.issue(claims{"groups": []any{"ml-team", 7}}),
	} {
		if id, err := v.Verify(context.Background(), raw); !errors.Is(err, ErrInvalidToken) || id != nil {
			t.Errorf("%s: Verify = %+v, %v", name, id, err)
		}
	}
	for name, c := range map[string]claims{
		"expired":   {"exp": f.now().Add(-2 * time.Minute).Unix()},
		"no expiry": {"exp": nil},
		"too old":   {"iat": f.now().Add(-25 * time.Hour).Unix(), "exp": f.now().Add(1000 * time.Hour).Unix()},
	} {
		if id, err := v.Verify(context.Background(), f.issue(c)); !errors.Is(err, ErrExpired) || id != nil {
			t.Errorf("%s: Verify = %+v, %v", name, id, err)
		}
	}
}

func TestWeakKeyIsNotUsed(t *testing.T) {
	f := newFake(t)
	f.published, f.signer = []string{"k1", "weak"}, "weak"
	if _, err := newTestVerifier(t, f, nil).Verify(context.Background(), f.issue(nil)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("a token signed with a 1024-bit key: %v", err)
	}
}

func TestAlgorithmsCanBeNarrowed(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, func(c *VerifierConfig) { c.Algorithms = []string{"ES256"} })
	if _, err := v.Verify(context.Background(), f.issue(nil)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("RS256 accepted although only ES256 is allowed: %v", err)
	}
}

func TestMappingIsDenyByDefault(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, nil)
	for name, c := range map[string]claims{
		"no groups":                 {"groups": nil},
		"empty groups":              {"groups": []string{}},
		"other group":               {"groups": []string{"guests"}},
		"different case":            {"groups": []string{"ML-Team"}},
		"longer name":               {"groups": []string{"ml-team-guests", "/ml-team"}},
		"group named as a user":     {"groups": []string{"u-boss"}},
		"user named as a group":     {"groups": nil, "sub": "ml-team"},
		"all groups in one string":  {"groups": "ml-team,ops"},
		"empty group matches no ''": {"groups": []string{""}},
	} {
		if id, err := v.Verify(context.Background(), f.issue(c)); !errors.Is(err, ErrNoAccess) || id != nil {
			t.Errorf("%s: Verify = %+v, %v", name, id, err)
		}
	}
}

func TestEveryMatchingRuleCountsInItsOwnAccount(t *testing.T) {
	f := newFake(t)
	id, err := newTestVerifier(t, f, nil).Verify(context.Background(), f.issue(claims{"groups": []string{"ml-team", "auditors"}}))
	if err != nil {
		t.Fatal(err)
	}
	if !id.Has(identity.RoleUser, "ml") || !id.Has(identity.RoleViewer, "finance") || id.Has(identity.RoleUser, "finance") {
		t.Errorf("grants = %v", id.Grants)
	}
}

func TestGroupOverage(t *testing.T) {
	f := newFake(t)
	link := claims{
		"groups":         nil,
		"_claim_names":   claims{"groups": "src1"},
		"_claim_sources": claims{"src1": claims{"endpoint": f.URL + "/graph"}},
	}
	for name, c := range map[string]claims{
		"linked":                link,
		"flag":                  {"groups": nil, "hasgroups": true},
		"flag as text":          {"groups": nil, "hasgroups": "true"},
		"flag beside a partial": {"hasgroups": true},
	} {
		_, err := newTestVerifier(t, f, nil).Verify(context.Background(), f.issue(c))
		if !errors.Is(err, ErrGroupOverage) || !strings.Contains(err.Error(), "Entra") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if f.count("/graph") != 0 {
		t.Error("the address in the token was contacted")
	}
	// Without group rules the missing groups do not matter.
	link["sub"] = "u-boss"
	byUser := newTestVerifier(t, f, func(c *VerifierConfig) { c.Rules = c.Rules[3:] })
	if _, err := byUser.Verify(context.Background(), f.issue(link)); err != nil {
		t.Errorf("a rule by user: %v", err)
	}
}

func TestUserNames(t *testing.T) {
	f := newFake(t)
	byEmail := func(c *VerifierConfig) {
		c.UsernameClaim = "email"
		c.Rules = append(c.Rules, Rule{User: "bob@example.com", Role: identity.RoleViewer, Accounts: []string{"finance"}})
	}
	id, err := newTestVerifier(t, f, byEmail).Verify(context.Background(), f.issue(nil))
	if err != nil || id.Name != "bob@example.com" || !id.Has(identity.RoleViewer, "finance") {
		t.Errorf("verified address: %+v, %v", id, err)
	}
	for name, c := range map[string]claims{
		"unverified":      {"email_verified": false},
		"not stated":      {"email_verified": nil},
		"verified as odd": {"email_verified": 1},
		"missing":         {"email": nil},
		"without subject": {"sub": nil},
	} {
		if _, err := newTestVerifier(t, f, byEmail).Verify(context.Background(), f.issue(c)); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("email %s: %v", name, err)
		}
	}
	for _, sub := range []string{"token:ci", "node:gpu1", "anonymous", "bob\x1b[2J", " bob"} {
		if _, err := newTestVerifier(t, f, nil).Verify(context.Background(), f.issue(claims{"sub": sub})); !errors.Is(err, ErrInvalidToken) {
			t.Errorf("name %q: %v", sub, err)
		}
	}
	id, err = newTestVerifier(t, f, func(c *VerifierConfig) { c.UsernamePrefix = "sso/" }).Verify(context.Background(), f.issue(nil))
	if err != nil || id.Name != "sso/u-1" {
		t.Errorf("prefix: %+v, %v", id, err)
	}
}

func TestKeyRotation(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, nil)
	ctx := context.Background()
	old := f.issue(nil)
	if _, err := v.Verify(ctx, old); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.published, f.signer, f.offset = []string{"k1", "k2"}, "k2", fetchEvery })
	if _, err := v.Verify(ctx, f.issue(nil)); err != nil {
		t.Errorf("token with a new key: %v", err)
	}
	if _, err := v.Verify(ctx, old); err != nil {
		t.Errorf("token with the previous key, still published: %v", err)
	}
	// A withdrawn key may be a stolen one, so it must stop working without any new key being seen.
	f.set(func() { f.published, f.offset = []string{"k2"}, f.offset+keysFresh })
	f.set(func() { f.signer = "k1" })
	if _, err := v.Verify(ctx, f.issue(nil)); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("token with a withdrawn key: %v", err)
	}
}

func TestProviderDown(t *testing.T) {
	f := newFake(t)
	ctx := context.Background()
	f.set(func() { f.down = true })
	v := newTestVerifier(t, f, nil)
	if err := v.Warm(ctx); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Warm = %v", err)
	}
	if _, err := v.Verify(ctx, f.issue(nil)); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrInvalidToken) {
		t.Errorf("down at the start: %v", err)
	}
	f.set(func() { f.down, f.offset = false, fetchEvery })
	if _, err := v.Verify(ctx, f.issue(nil)); err != nil {
		t.Errorf("after it came back: %v", err)
	}
	f.set(func() { f.down, f.offset = true, f.offset+keysStale-time.Minute })
	if _, err := v.Verify(ctx, f.issue(nil)); err != nil {
		t.Errorf("down, with keys from before: %v", err)
	}
	if _, err := v.Verify(ctx, f.issue(claims{"aud": "other"})); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("down, bad token: %v", err)
	}
	f.set(func() { f.offset += time.Hour })
	if _, err := v.Verify(ctx, f.issue(nil)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("down for too long: %v", err)
	}
}

func TestSlowProviderDoesNotHoldUpKnownKeys(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, nil)
	if err := v.Warm(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.offset = keysFresh })
	raw := f.issue(nil)
	now := f.now()
	v.p.now = func() time.Time { return now } // f.now would wait for the lock
	f.mu.Lock()
	defer f.mu.Unlock()
	start := time.Now()
	if _, err := v.Verify(context.Background(), raw); err != nil {
		t.Error(err)
	}
	if d := time.Since(start); d > staleWait+3*time.Second {
		t.Errorf("waited %v for a provider that hangs", d)
	}
}

func TestForgedTokensDoNotFloodTheProvider(t *testing.T) {
	f := newFake(t)
	v := newTestVerifier(t, f, nil)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 10 {
				_, _ = v.Verify(context.Background(), sign(claims{"alg": "RS256", "kid": "new"}, claims{}, rs256("attacker")))
			}
		})
	}
	wg.Wait()
	if n := f.count("/keys"); n != 1 {
		t.Errorf("100 forged tokens caused %d requests for keys", n)
	}
}

func TestProviderMustUseHTTPSAndNotRedirect(t *testing.T) {
	f := newFake(t)
	for _, issuer := range []string{
		"", "http://idp.example", "idp.example", "https://u:p@idp.example", "https://",
		"https://login.microsoftonline.com/common/v2.0",
	} {
		if _, err := NewVerifier(VerifierConfig{Issuer: issuer, ClientIDs: []string{"x"}, Rules: rules()}); err == nil {
			t.Errorf("issuer %q was accepted", issuer)
		}
	}
	for field, value := range map[string]string{
		"jwks_uri": "http://idp.example/keys", "token_endpoint": "http://idp.example/token",
		"device_authorization_endpoint": "http://idp.example/device", "authorization_endpoint": "javascript:alert(1)",
		"issuer": "https://evil.example",
	} {
		f.set(func() { f.meta = claims{field: value} })
		if err := newTestVerifier(t, f, nil).Warm(context.Background()); err == nil {
			t.Errorf("%s = %q was accepted", field, value)
		}
	}
	f.set(func() { f.meta = claims{} })
	moved := httptest.NewTLSServer(http.RedirectHandler(f.URL+"/keys", http.StatusTemporaryRedirect))
	defer moved.Close()
	f.set(func() { f.meta = claims{"jwks_uri": moved.URL} })
	hc := f.Client()
	hc.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true // two test servers, one client
	if err := newTestVerifier(t, f, func(c *VerifierConfig) { c.HTTPClient = hc }).Warm(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "redirect") {
		t.Errorf("redirect: %v", err)
	}
}

func TestHugeResponseIsCutOff(t *testing.T) {
	f := newFake(t)
	f.meta = claims{"padding": strings.Repeat("x", maxResponseBytes)}
	if err := newTestVerifier(t, f, nil).Warm(context.Background()); err == nil {
		t.Error("a response above the limit was read")
	}
}

func TestPrivateCA(t *testing.T) {
	if _, err := NewHTTPClient([]byte("nonsense")); err == nil {
		t.Error("a file without certificates was accepted")
	}
	f := newFake(t)
	v := newTestVerifier(t, f, func(c *VerifierConfig) { c.HTTPClient = nil })
	if err := v.Warm(context.Background()); err == nil {
		t.Error("a provider with an unknown certificate was trusted")
	}
}

func TestVerifierConfig(t *testing.T) {
	good := func() VerifierConfig {
		return VerifierConfig{Issuer: "https://idp.example", ClientIDs: []string{"tasch"}, Rules: rules()}
	}
	if _, err := NewVerifier(good()); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*VerifierConfig){
		"no client ID":      func(c *VerifierConfig) { c.ClientIDs = nil },
		"empty client ID":   func(c *VerifierConfig) { c.ClientIDs = []string{"a", ""} },
		"none":              func(c *VerifierConfig) { c.Algorithms = []string{"RS256", "none"} },
		"HMAC":              func(c *VerifierConfig) { c.Algorithms = []string{"HS256"} },
		"an hour of skew":   func(c *VerifierConfig) { c.ClockSkew = time.Hour },
		"negative skew":     func(c *VerifierConfig) { c.ClockSkew = -1 },
		"negative age":      func(c *VerifierConfig) { c.MaxTokenAge = -1 },
		"no rules":          func(c *VerifierConfig) { c.Rules = nil },
		"rule for nobody":   func(c *VerifierConfig) { c.Rules[0].Group = "" },
		"rule for both":     func(c *VerifierConfig) { c.Rules[0].User = "bob" },
		"rule, no accounts": func(c *VerifierConfig) { c.Rules[0].Accounts = nil },
		"rule for workers":  func(c *VerifierConfig) { c.Rules[0].Role, c.Rules[0].Accounts = identity.RoleWorker, nil },
	} {
		cfg := good()
		cfg.Rules = slices.Clone(cfg.Rules)
		change(&cfg)
		if _, err := NewVerifier(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
