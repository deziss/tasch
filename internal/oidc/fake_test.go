package oidc

import (
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

type claims = map[string]any

// testKey makes each RSA key once; generating them dominates the running time otherwise.
var testKey = func() func(name string) *rsa.PrivateKey {
	var mu sync.Mutex
	keys := map[string]*rsa.PrivateKey{}
	return func(name string) *rsa.PrivateKey {
		mu.Lock()
		defer mu.Unlock()
		if keys[name] == nil {
			bits := 2048
			if name == "weak" {
				bits = 1024
			}
			k, err := rsa.GenerateKey(rand.Reader, bits)
			if err != nil {
				panic(err)
			}
			keys[name] = k
		}
		return keys[name]
	}
}()

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// sign builds a token by hand, because libraries refuse to make the bad ones.
func sign(header, body claims, signature func(input []byte) []byte) string {
	h, _ := json.Marshal(header)
	b, _ := json.Marshal(body)
	input := b64(h) + "." + b64(b)
	return input + "." + b64(signature([]byte(input)))
}

func rs256(key string) func([]byte) []byte {
	return func(input []byte) []byte {
		sum := sha256.Sum256(input)
		sig, err := rsa.SignPKCS1v15(nil, testKey(key), crypto.SHA256, sum[:])
		if err != nil {
			panic(err)
		}
		return sig
	}
}

func hs256(secret []byte) func([]byte) []byte {
	return func(input []byte) []byte {
		m := hmac.New(sha256.New, secret)
		m.Write(input)
		return m.Sum(nil)
	}
}

// fakeProvider is an OpenID Connect provider on this machine.
type fakeProvider struct {
	*httptest.Server
	t *testing.T

	mu        sync.Mutex
	offset    time.Duration
	down      bool
	published []string // key IDs; each is also the name of its key
	signer    string
	meta      claims                // changes to the discovery document
	token     claims                // changes to issued ID tokens
	onToken   func(url.Values) bool // may refuse a token request
	pending   int                   // device polls to answer with authorization_pending
	codes     map[string]url.Values
	refresh   string // the one valid refresh token
	rotations int
	hits      map[string]int
	forms     []url.Values
}

func newFake(t *testing.T) *fakeProvider {
	t.Helper()
	f := &fakeProvider{
		t: t, published: []string{"k1"}, signer: "k1", meta: claims{}, token: claims{},
		codes: map[string]url.Values{}, hits: map[string]int{},
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeProvider) set(change func()) { f.mu.Lock(); defer f.mu.Unlock(); change() }

func (f *fakeProvider) count(path string) int { f.mu.Lock(); defer f.mu.Unlock(); return f.hits[path] }

func (f *fakeProvider) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.time() }
func (f *fakeProvider) time() time.Time {
	return time.Now().Add(f.offset)
}

func (f *fakeProvider) claims(change claims) claims {
	now := f.time()
	c := claims{
		"iss": f.URL, "sub": "u-1", "aud": "tasch", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"email": "bob@example.com", "email_verified": true, "groups": []string{"ml-team"},
	}
	maps.Copy(c, change)
	for k, v := range c {
		if v == nil {
			delete(c, k)
		}
	}
	return c
}

// issue returns a properly signed token with the given changes; nil removes a claim.
func (f *fakeProvider) issue(change claims) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sign(claims{"alg": "RS256", "kid": f.signer}, f.claims(change), rs256(f.signer))
}

func (f *fakeProvider) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hits[r.URL.Path]++
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if f.down {
		reply(http.StatusServiceUnavailable, claims{})
		return
	}
	_ = r.ParseForm()
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		doc := claims{
			"issuer": f.URL, "authorization_endpoint": f.URL + "/authorize", "token_endpoint": f.URL + "/token",
			"device_authorization_endpoint": f.URL + "/device", "jwks_uri": f.URL + "/keys",
			"scopes_supported":                      []string{"openid", "offline_access"},
			"id_token_signing_alg_values_supported": []string{"RS256", "HS256", "none"},
		}
		maps.Copy(doc, f.meta)
		reply(200, doc)
	case "/keys":
		keys := []claims{
			{"kty": "RSA", "kid": "enc", "use": "enc", "alg": "RSA-OAEP", "n": b64(testKey("enc").N.Bytes()), "e": "AQAB"},
			{"kty": "FUTURE", "kid": "x"},
			{"kty": "oct", "kid": "shared", "k": b64([]byte("published by mistake"))},
		}
		for _, id := range f.published {
			pub := testKey(id).PublicKey
			keys = append(keys, claims{"kty": "RSA", "use": "sig", "kid": id, "n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())})
		}
		reply(200, claims{"keys": keys})
	case "/device":
		f.codes["device"] = r.PostForm
		reply(200, claims{
			"device_code": "device", "user_code": "ABCD-EFGH", "interval": 1, "expires_in": 600,
			"verification_uri": f.URL + "/activate", "verification_uri_complete": f.URL + "/activate?c=ABCD-EFGH",
		})
	case "/token":
		f.forms = append(f.forms, r.PostForm)
		f.exchange(r.PostForm, reply)
	default:
		reply(404, claims{})
	}
}

func (f *fakeProvider) exchange(form url.Values, reply func(int, any)) {
	refuse := func(code string) { reply(400, claims{"error": code}) }
	if f.onToken != nil && !f.onToken(form) {
		refuse("invalid_client")
		return
	}
	extra := maps.Clone(f.token)
	switch form.Get("grant_type") {
	case "refresh_token":
		if form.Get("refresh_token") != f.refresh {
			refuse("invalid_grant")
			return
		}
		f.rotations++
	default:
		name := form.Get("code")
		if name == "" {
			name = form.Get("device_code")
			if f.pending > 0 {
				f.pending--
				refuse("authorization_pending")
				return
			}
		}
		asked, ok := f.codes[name]
		sum := sha256.Sum256([]byte(form.Get("code_verifier")))
		if !ok || asked.Get("code_challenge_method") != "S256" || asked.Get("code_challenge") != b64(sum[:]) ||
			asked.Get("redirect_uri") != form.Get("redirect_uri") {
			refuse("invalid_grant")
			return
		}
		delete(f.codes, name)
		if n := asked.Get("nonce"); n != "" {
			if _, changed := extra["nonce"]; !changed {
				extra["nonce"] = n
			}
		}
	}
	f.refresh = rand.Text()
	reply(200, claims{
		"access_token": "opaque", "token_type": "Bearer", "expires_in": 3600, "refresh_token": f.refresh,
		"id_token": sign(claims{"alg": "RS256", "kid": f.signer}, f.claims(extra), rs256(f.signer)),
	})
}

// browser plays the person: it opens the address, agrees, and returns where the provider sends them.
func (f *fakeProvider) browser(address string) (redirect string, asked url.Values) {
	u, err := url.Parse(address)
	if err != nil {
		f.t.Error(err)
	}
	asked = u.Query()
	code := rand.Text()
	f.set(func() { f.codes[code] = asked })
	return asked.Get("redirect_uri") + "?" + url.Values{"state": {asked.Get("state")}, "code": {code}}.Encode(), asked
}

func publicPEM(key string) []byte {
	der, _ := x509.MarshalPKIXPublicKey(&testKey(key).PublicKey)
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}
