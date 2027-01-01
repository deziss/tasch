package oidc

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestClient(t *testing.T, f *fakeProvider, change func(*ClientConfig)) *Client {
	t.Helper()
	cfg := ClientConfig{Issuer: f.URL, ClientID: "tasch", HTTPClient: f.Client(), Now: f.now}
	if change != nil {
		change(&cfg)
	}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func timeout(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// get calls the callback as a browser would and returns the status.
func get(t *testing.T, address string) int {
	t.Helper()
	resp, err := http.Get(address)
	if err != nil {
		t.Errorf("calling back: %v", err)
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestLoginBrowser(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost"} {
		f := newFake(t)
		c := newTestClient(t, f, func(c *ClientConfig) { c.RedirectHost, c.Scopes = host, []string{"groups"} })
		s, err := c.LoginBrowser(timeout(t, 10*time.Second), func(address string) error {
			back, asked := f.browser(address)
			if asked.Get("code_challenge_method") != "S256" || len(asked.Get("state")) < 20 || len(asked.Get("nonce")) < 20 ||
				asked.Get("state") == asked.Get("nonce") {
				t.Errorf("the request lacks a protection: %v", asked)
			}
			if got := asked.Get("scope"); got != "openid profile email offline_access groups" {
				t.Errorf("scope = %q", got)
			}
			if u, _ := url.Parse(asked.Get("redirect_uri")); u.Hostname() != host {
				t.Errorf("redirect address %v", u)
			}
			if got := get(t, back); got != 200 {
				t.Errorf("callback = %d", got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if s.Subject != "u-1" || s.RefreshToken == "" {
			t.Errorf("session = %+v", s)
		}
		if _, err := newTestVerifier(t, f, nil).Verify(context.Background(), s.IDToken); err != nil {
			t.Errorf("the master refuses the token: %v", err)
		}
	}
}

func TestCallbackRefusesForeignAnswers(t *testing.T) {
	f := newFake(t)
	_, err := newTestClient(t, f, nil).LoginBrowser(timeout(t, 10*time.Second), func(address string) error {
		back, asked := f.browser(address)
		with := func(change func(url.Values)) string {
			u, _ := url.Parse(back)
			q := u.Query()
			change(q)
			u.RawQuery = q.Encode()
			return u.String()
		}
		for name, a := range map[string]string{
			"no state":       with(func(q url.Values) { q.Del("state") }),
			"wrong state":    with(func(q url.Values) { q.Set("state", "guess") }),
			"two states":     with(func(q url.Values) { q.Add("state", "x") }),
			"two codes":      with(func(q url.Values) { q.Add("code", "x") }),
			"no code":        with(func(q url.Values) { q.Del("code") }),
			"other provider": with(func(q url.Values) { q.Set("iss", "https://evil.example") }),
			"error, unasked": with(func(q url.Values) { q.Del("state"); q.Set("error", "access_denied") }),
		} {
			if got := get(t, a); got != http.StatusBadRequest {
				t.Errorf("%s: status %d", name, got)
			}
		}
		rebound, _ := http.NewRequest("GET", back, nil)
		rebound.Host = "evil.example"
		post, _ := http.NewRequest("POST", back, nil)
		for name, r := range map[string]*http.Request{"another host name": rebound, "POST": post} {
			if resp, err := http.DefaultClient.Do(r); err != nil || resp.StatusCode != http.StatusBadRequest {
				t.Errorf("%s: %v, %v", name, resp, err)
			} else {
				resp.Body.Close()
			}
		}
		// None of that ended the sign-in, and the state works once.
		if got := get(t, back); got != 200 {
			t.Errorf("the real answer: status %d", got)
		}
		replay, err := http.Get(with(func(q url.Values) { q.Set("code", "attacker"); q.Set("state", asked.Get("state")) }))
		if err == nil { // the server may be gone already, which is as good
			if replay.StatusCode != http.StatusBadRequest {
				t.Errorf("replayed state: status %d", replay.StatusCode)
			}
			replay.Body.Close()
		}
		return nil
	})
	if err != nil {
		t.Errorf("the sign-in failed: %v", err)
	}
}

func TestStateWorksOnce(t *testing.T) {
	cb := &callback{host: "127.0.0.1:1", state: "s", issuer: "https://idp", needIssuer: true, result: make(chan answer, 1)}
	call := func(query string) int {
		r, _ := http.NewRequest("GET", "http://127.0.0.1:1/callback?"+query, nil)
		w := &recorder{header: http.Header{}}
		cb.ServeHTTP(w, r)
		return w.status
	}
	if got := call("state=s&code=a"); got != 400 {
		t.Errorf("without the issuer this provider always sends: %d", got)
	}
	if got := call("state=s&code=a&iss=https://idp"); got != 200 {
		t.Errorf("first use: %d", got)
	}
	if got := call("state=s&code=b&iss=https://idp"); got != 400 {
		t.Errorf("second use: %d", got)
	}
	if a := <-cb.result; a.code != "a" {
		t.Errorf("code = %q", a.code)
	}
}

type recorder struct {
	header http.Header
	status int
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(s int)           { r.status = s }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }

func TestLoginRefusesABadTokenResponse(t *testing.T) {
	for name, token := range map[string]claims{
		"nonce of another sign-in": {"nonce": "replayed"},
		"no nonce":                 {"nonce": nil},
		"another audience":         {"aud": "other"},
		"another issuer":           {"iss": "https://evil.example"},
		"swapped access token":     {"at_hash": "AAAAAAAAAAAAAAAAAAAAAA"},
	} {
		f := newFake(t)
		f.token = token
		_, err := newTestClient(t, f, nil).LoginBrowser(timeout(t, 10*time.Second), func(address string) error {
			back, _ := f.browser(address)
			get(t, back)
			return nil
		})
		if !errors.Is(err, ErrInvalidToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStolenCodeIsUselessWithoutTheVerifier(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, nil)
	_, err := c.LoginBrowser(timeout(t, 10*time.Second), func(address string) error {
		// The attacker puts a code from their own sign-in into the victim's answer.
		_, mine := f.browser(address)
		theirs := url.Values{"code_challenge": {"attackers"}, "code_challenge_method": {"S256"}, "redirect_uri": {mine.Get("redirect_uri")}}
		f.set(func() { f.codes["injected"] = theirs })
		get(t, mine.Get("redirect_uri")+"?state="+mine.Get("state")+"&code=injected")
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Errorf("injected code: %v", err)
	}
}

func TestLoginEnds(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, nil)
	var redirect string
	_, err := c.LoginBrowser(timeout(t, 200*time.Millisecond), func(address string) error {
		_, asked := f.browser(address)
		redirect = asked.Get("redirect_uri")
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("nobody answered: %v", err)
	}
	u, _ := url.Parse(redirect)
	if conn, err := net.Dial("tcp", u.Host); err == nil {
		conn.Close()
		t.Error("the port is still open after the sign-in ended")
	}
	_, err = c.LoginBrowser(timeout(t, 5*time.Second), func(address string) error {
		_, asked := f.browser(address)
		get(t, asked.Get("redirect_uri")+"?"+url.Values{
			"state": {asked.Get("state")}, "error": {"access_denied"}, "error_description": {"no\x1b[2J"}}.Encode())
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "access_denied") || strings.Contains(err.Error(), "\x1b") {
		t.Errorf("refused by the person: %q", err)
	}
	if _, err := c.LoginBrowser(timeout(t, 5*time.Second), func(string) error { return errors.New("no browser") }); err == nil {
		t.Error("the browser did not start, but the sign-in went on")
	}
}

func TestLoginDevice(t *testing.T) {
	f := newFake(t)
	f.pending = 1
	var shown DevicePrompt
	s, err := newTestClient(t, f, nil).LoginDevice(timeout(t, 20*time.Second), func(p DevicePrompt) { shown = p })
	if err != nil {
		t.Fatal(err)
	}
	if shown.Code != "ABCD-EFGH" || shown.URL != f.URL+"/activate" || shown.URLWithCode == "" || s.Subject != "u-1" {
		t.Errorf("prompt = %+v, session = %+v", shown, s)
	}
	f.set(func() { f.token = claims{"aud": "other"} })
	if _, err := newTestClient(t, f, nil).LoginDevice(timeout(t, 20*time.Second), func(DevicePrompt) {}); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("token for another audience: %v", err)
	}
	f.set(func() { f.meta = claims{"device_authorization_endpoint": ""} })
	if _, err := newTestClient(t, f, nil).LoginDevice(timeout(t, 5*time.Second), func(DevicePrompt) {}); !errors.Is(err, ErrNoDeviceFlow) {
		t.Errorf("provider without the device flow: %v", err)
	}
}

func TestClientSecretIsSentTheWayTheProviderAsks(t *testing.T) {
	f := newFake(t)
	var inForm []bool
	f.onToken = func(form url.Values) bool {
		inForm = append(inForm, form.Get("client_secret") == "s3cret")
		return true
	}
	login := func() {
		_, err := newTestClient(t, f, func(c *ClientConfig) { c.ClientSecret = "s3cret" }).
			LoginBrowser(timeout(t, 10*time.Second), func(address string) error {
				back, _ := f.browser(address)
				get(t, back)
				return nil
			})
		if err != nil {
			t.Error(err)
		}
	}
	login()
	f.set(func() { f.meta = claims{"token_endpoint_auth_methods_supported": []string{"client_secret_post"}} })
	login()
	if len(inForm) != 2 || inForm[0] || !inForm[1] {
		t.Errorf("secret in the form: %v, want once per sign-in: false, true", inForm)
	}
}

func signedIn(t *testing.T, f *fakeProvider, c *Client) *Session {
	t.Helper()
	s, err := c.LoginBrowser(timeout(t, 10*time.Second), func(address string) error {
		back, _ := f.browser(address)
		get(t, back)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFreshRefreshesOnceForManyCommands(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, nil)
	store, _ := NewSessions(t.TempDir())
	first := signedIn(t, f, c)
	if err := store.Save("m1:50051", first); err != nil {
		t.Fatal(err)
	}
	if s, err := store.Fresh(context.Background(), "m1:50051", c); err != nil || s.IDToken != first.IDToken {
		t.Errorf("a current session was not used as it is: %v", err)
	}
	f.set(func() { f.offset = 2 * time.Hour })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			s, err := store.Fresh(context.Background(), "m1:50051", c)
			if err != nil || s.IDToken == first.IDToken {
				t.Errorf("Fresh = %v, %v", s, err)
			}
		})
	}
	wg.Wait()
	f.set(func() {
		if f.rotations != 1 {
			t.Errorf("the refresh token was used %d times", f.rotations)
		}
	})
}

func TestRefreshFailures(t *testing.T) {
	f := newFake(t)
	c := newTestClient(t, f, nil)
	s := signedIn(t, f, c)
	ctx := context.Background()

	other := newFake(t)
	if _, err := newTestClient(t, other, nil).Refresh(ctx, s); !errors.Is(err, ErrLoginRequired) || len(other.forms) != 0 {
		t.Errorf("the refresh token was sent to another provider: %v", err)
	}
	f.set(func() { f.token = claims{"sub": "u-2"} })
	if _, err := c.Refresh(ctx, s); err == nil {
		t.Error("a refresh that changed the person was accepted")
	}
	// That used up the token, which looks like a session ended at the provider.
	if _, err := c.Refresh(ctx, s); !errors.Is(err, ErrLoginRequired) {
		t.Errorf("used refresh token: %v", err)
	}
	store, _ := NewSessions(t.TempDir())
	if _, err := store.Fresh(ctx, "m1", c); !errors.Is(err, ErrLoginRequired) {
		t.Errorf("never signed in: %v", err)
	}
	_ = store.Save("m1", s)
	f.set(func() { f.down, f.offset = true, time.Hour-30*time.Second })
	if got, err := store.Fresh(ctx, "m1", c); err != nil || got.IDToken != s.IDToken {
		t.Errorf("provider down, token valid for 30 s more: %v", err)
	}
	f.set(func() { f.offset = 2 * time.Hour })
	if _, err := store.Fresh(ctx, "m1", c); err == nil {
		t.Error("an expired session was returned")
	}
}

func TestSessionFiles(t *testing.T) {
	dir := t.TempDir()
	store, _ := NewSessions(dir)
	for _, name := range []string{"m1:50051", "../../escape", `C:\x`} {
		if err := store.Save(name, &Session{Subject: name}); err != nil {
			t.Fatal(err)
		}
		if s, err := store.Load(name); err != nil || s.Subject != name {
			t.Errorf("Load(%q) = %v, %v", name, s, err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) != 3 {
		t.Errorf("files = %v", files)
	}
	if err := store.Delete("m1:50051"); err != nil {
		t.Error(err)
	}
	if err := store.Delete("m1:50051"); err != nil {
		t.Errorf("deleting twice: %v", err)
	}
	if _, err := store.Load("m1:50051"); !errors.Is(err, ErrLoginRequired) {
		t.Errorf("after deleting: %v", err)
	}
}

func TestLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	unlock, err := lockFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockFile(timeout(t, 120*time.Millisecond), path); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("second lock: %v", err)
	}
	unlock()
	again, err := lockFile(timeout(t, time.Second), path)
	if err != nil {
		t.Fatalf("after unlocking: %v", err)
	}
	again()
}

func TestClientConfig(t *testing.T) {
	for name, cfg := range map[string]ClientConfig{
		"plain http":   {Issuer: "http://idp.example", ClientID: "x"},
		"no client ID": {Issuer: "https://idp.example"},
		"open address": {Issuer: "https://idp.example", ClientID: "x", RedirectHost: "0.0.0.0"},
		"bad port":     {Issuer: "https://idp.example", ClientID: "x", RedirectPort: 70000},
	} {
		if _, err := NewClient(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSessionsDefaultToThePersonsOwnDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("AppData", home)
	s, err := NewSessions("")
	if err != nil || !strings.HasPrefix(s.dir, home) {
		t.Errorf("dir = %q, %v", s.dir, err)
	}
	if _, err := os.Stat(s.dir); err == nil {
		t.Error("asking for the location created it")
	}
}
