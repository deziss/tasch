package tokens

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/identity"
)

var admin = &identity.Identity{Name: "root", Grants: []identity.Grant{{Role: identity.RoleAdmin, Account: identity.AllAccounts}}}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func setup(t *testing.T) (*Service, *Memory, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)}
	m := NewMemory()
	return New(m, Options{Now: c.now}), m, c
}

func request() CreateRequest {
	return CreateRequest{Name: "ci", Role: identity.RoleUser, Accounts: []string{"ml"}, TTL: time.Hour}
}

func create(t *testing.T, s *Service, r CreateRequest) (string, Record) {
	t.Helper()
	raw, rec, err := s.Create(context.Background(), admin, r)
	if err != nil {
		t.Fatal(err)
	}
	return raw, rec
}

func TestCreateAndVerify(t *testing.T) {
	s, _, _ := setup(t)
	raw, rec := create(t, s, request())
	id, err := s.Verify(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if id.Name != "token:ci" || id.Subject != rec.ID || !id.Expires.Equal(rec.ExpiresAt) ||
		!id.Has(identity.RoleUser, "ml") || id.Has(identity.RoleUser, "other") || id.Has(identity.RoleOperator, "ml") {
		t.Errorf("identity = %+v", id)
	}
	if rec.CreatedBy != "root" {
		t.Errorf("creator = %q", rec.CreatedBy)
	}
	if !IsToken(raw) || IsToken("eyJhbGciOi.x.y") {
		t.Error("IsToken does not recognise the prefix")
	}
}

func TestTheStoreNeverSeesTheToken(t *testing.T) {
	s, m, _ := setup(t)
	raw, rec := create(t, s, request())
	secret := raw[strings.LastIndex(raw, "_")+1:]
	if len(secret) < 52 {
		t.Errorf("secret has %d base32 characters, want 256 bits", len(secret))
	}
	recs, _ := m.List(context.Background())
	if dump := fmt.Sprintf("%+v %q %+v", recs, recs, rec); strings.Contains(dump, secret) {
		t.Error("the stored record contains the token")
	}
	other, _ := create(t, s, CreateRequest{Name: "ci2", Role: identity.RoleUser, Accounts: []string{"ml"}, TTL: time.Hour})
	if other == raw {
		t.Error("two tokens are the same")
	}
}

func TestForgedTokens(t *testing.T) {
	s, _, _ := setup(t)
	raw, rec := create(t, s, request())
	other, _ := create(t, s, CreateRequest{Name: "b", Role: identity.RoleAdmin, Accounts: []string{"*"}, TTL: time.Hour})
	last := byte('a')
	if raw[len(raw)-2] == last {
		last = 'b'
	}
	for name, forged := range map[string]string{
		"empty":                     "",
		"prefix only":               Prefix,
		"no secret":                 Prefix + rec.ID + "_",
		"hash as the secret":        fmt.Sprintf("%s%s_%x", Prefix, rec.ID, rec.Hash),
		"one character changed":     raw[:len(raw)-2] + string(last) + raw[len(raw)-1:],
		"truncated":                 raw[:len(raw)-1],
		"extended":                  raw + "a",
		"upper case":                strings.ToUpper(raw),
		"another token's ID":        other[:len(Prefix)+idLen] + raw[len(Prefix)+idLen:],
		"unknown ID":                Prefix + strings.Repeat("0", idLen) + raw[len(Prefix)+idLen:],
		"surrounding space":         " " + raw,
		"very long":                 raw + strings.Repeat("a", 1<<20),
		"another product's prefix":  "ghp_" + raw,
		"prefix of a stored record": raw[:len(Prefix)+idLen],
	} {
		if id, err := s.Verify(context.Background(), forged); !errors.Is(err, ErrInvalid) || id != nil {
			t.Errorf("%s: Verify = %v, %v", name, id, err)
		}
	}
}

func TestExpiry(t *testing.T) {
	s, _, c := setup(t)
	raw, _ := create(t, s, request())
	c.add(time.Hour - time.Second)
	if _, err := s.Verify(context.Background(), raw); err != nil {
		t.Errorf("refused a second early: %v", err)
	}
	c.add(time.Second)
	if _, err := s.Verify(context.Background(), raw); !errors.Is(err, ErrExpired) {
		t.Errorf("at the expiry: %v", err)
	}
}

func TestRevocationIsImmediate(t *testing.T) {
	s, _, _ := setup(t)
	raw, rec := create(t, s, request())
	if _, err := s.Verify(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(context.Background(), admin, rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(context.Background(), raw); !errors.Is(err, ErrRevoked) {
		t.Errorf("after revoking: %v", err)
	}
	if err := s.Revoke(context.Background(), admin, rec.ID); err != nil {
		t.Errorf("revoking twice: %v", err)
	}
	// The name can be used again, and the old token stays dead.
	if _, _, err := s.Create(context.Background(), admin, request()); err != nil {
		t.Errorf("reusing the name of a revoked token: %v", err)
	}
	if _, err := s.Verify(context.Background(), raw); !errors.Is(err, ErrRevoked) {
		t.Errorf("after reusing the name: %v", err)
	}
}

func TestOnlyAdminsOfTheAccountCreateAndRevoke(t *testing.T) {
	s, _, _ := setup(t)
	_, rec := create(t, s, request())
	_, clusterRec := create(t, s, CreateRequest{Name: "all", Role: identity.RoleViewer, Accounts: []string{"*"}, TTL: time.Hour})
	who := func(role identity.Role, account string) *identity.Identity {
		return &identity.Identity{Name: "x", Grants: []identity.Grant{{Role: role, Account: account}}}
	}
	for name, by := range map[string]*identity.Identity{
		"nobody": nil, "operator": who(identity.RoleOperator, "*"), "worker": who(identity.RoleWorker, "*"),
		"admin of another account": who(identity.RoleAdmin, "finance"),
	} {
		r := request()
		r.Name = "new"
		if _, _, err := s.Create(context.Background(), by, r); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s created a token: %v", name, err)
		}
		if err := s.Revoke(context.Background(), by, rec.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s revoked a token: %v", name, err)
		}
	}
	ml := who(identity.RoleAdmin, "ml")
	for name, r := range map[string]CreateRequest{
		"cluster-wide": {Name: "a", Role: identity.RoleViewer, Accounts: []string{"*"}, TTL: time.Hour},
		"two accounts": {Name: "b", Role: identity.RoleViewer, Accounts: []string{"ml", "finance"}, TTL: time.Hour},
		"worker":       {Name: "c", Role: identity.RoleWorker, TTL: time.Hour},
	} {
		if _, _, err := s.Create(context.Background(), ml, r); !errors.Is(err, ErrForbidden) {
			t.Errorf("an admin of one account created a %s token: %v", name, err)
		}
	}
	if err := s.Revoke(context.Background(), ml, clusterRec.ID); !errors.Is(err, ErrForbidden) {
		t.Errorf("an admin of one account revoked a cluster-wide token: %v", err)
	}
	r := request()
	r.Name = "mine"
	if _, _, err := s.Create(context.Background(), ml, r); err != nil {
		t.Errorf("an admin could not create a token in their own account: %v", err)
	}
}

func TestBadRequests(t *testing.T) {
	s, _, _ := setup(t)
	create(t, s, request())
	for name, change := range map[string]func(*CreateRequest){
		"no name":           func(r *CreateRequest) { r.Name = "" },
		"control in name":   func(r *CreateRequest) { r.Name = "a\nb" },
		"no expiry":         func(r *CreateRequest) { r.TTL = 0 },
		"negative expiry":   func(r *CreateRequest) { r.TTL = -time.Hour },
		"ten years":         func(r *CreateRequest) { r.TTL = 10 * 365 * 24 * time.Hour },
		"no accounts":       func(r *CreateRequest) { r.Accounts = nil },
		"unknown role":      func(r *CreateRequest) { r.Role = "root" },
		"name already used": func(r *CreateRequest) { r.Name = "ci" },
	} {
		r := request()
		r.Name = "fresh"
		change(&r)
		if _, _, err := s.Create(context.Background(), admin, r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// failing is a store that is down, as a replicated one is without a majority.
type failing struct {
	Store
	get, touch error
	touches    int
}

func (f *failing) Get(ctx context.Context, id string) (Record, error) {
	if f.get != nil {
		return Record{}, f.get
	}
	return f.Store.Get(ctx, id)
}

func (f *failing) Touch(ctx context.Context, id string, at time.Time) error {
	f.touches++
	if f.touch != nil {
		return f.touch
	}
	return f.Store.Touch(ctx, id, at)
}

func TestStoreFailureRefuses(t *testing.T) {
	_, m, c := setup(t)
	f := &failing{Store: m}
	s := New(f, Options{Now: c.now})
	raw, _ := create(t, s, request())
	f.get = errors.New("no leader")
	if _, err := s.Verify(context.Background(), raw); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Verify = %v, want ErrUnavailable", err)
	}
}

func TestLastUse(t *testing.T) {
	_, m, c := setup(t)
	f := &failing{Store: m}
	s := New(f, Options{Now: c.now})
	raw, rec := create(t, s, request())
	for range 100 {
		if _, err := s.Verify(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
	}
	if f.touches != 1 {
		t.Errorf("100 uses caused %d writes, want 1", f.touches)
	}
	if _, err := s.Verify(context.Background(), raw+"a"); err == nil || f.touches != 1 {
		t.Error("a forged token changed the last use")
	}
	c.add(2 * time.Minute)
	f.touch = errors.New("no leader")
	if _, err := s.Verify(context.Background(), raw); err != nil {
		t.Errorf("a valid token was refused because its last use could not be recorded: %v", err)
	}
	got, _ := m.Get(context.Background(), rec.ID)
	if want := c.now().Add(-2 * time.Minute); !got.LastUsedAt.Equal(want) {
		t.Errorf("last use = %v, want %v", got.LastUsedAt, want)
	}
}

func TestMemoryHandsOutCopies(t *testing.T) {
	s, m, _ := setup(t)
	raw, rec := create(t, s, request())
	rec.Accounts[0] = "finance"
	got, _ := m.Get(context.Background(), rec.ID)
	got.Accounts[0] = "finance"
	id, err := s.Verify(context.Background(), raw)
	if err != nil || !id.Has(identity.RoleUser, "ml") {
		t.Errorf("changing a returned record changed the store: %+v, %v", id, err)
	}
}

func TestConcurrentUse(t *testing.T) {
	s, _, _ := setup(t)
	raw, rec := create(t, s, request())
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				_, _ = s.Verify(context.Background(), raw)
				_, _ = s.List(context.Background())
			}
		})
	}
	_ = s.Revoke(context.Background(), admin, rec.ID)
	if _, err := s.Verify(context.Background(), raw); !errors.Is(err, ErrRevoked) {
		t.Errorf("accepted after Revoke returned: %v", err)
	}
	wg.Wait()
}
