// Package tokens issues and checks service tokens: credentials for scripts and CI, which cannot sign
// in through a browser.
//
// A token looks like tasch_<id>_<secret>. The prefix lets secret scanners find leaked ones. The ID is
// public and finds the record; the secret is 256 random bits, of which only a SHA-256 hash is kept.
// A slow password hash would add nothing at that entropy and would cost CPU on every request.
//
// Wiring: internal/auth calls Verify for every bearer value for which IsToken is true, before it
// tries OpenID Connect and the principals from the configuration. Three admin RPCs create, list and
// revoke. A Store kept in the replicated state replaces Memory. RPC replies must leave out Hash.
package tokens

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/deziss/tasch/internal/identity"
)

// Prefix starts every service token.
const Prefix = "tasch_"

const (
	idLen     = 16 // hex characters
	secretLen = 52 // base32 characters, 256 bits
	tokenLen  = len(Prefix) + idLen + 1 + secretLen

	// touchEvery limits how often a token's last use is written, since each write may go through
	// Raft.
	touchEvery = time.Minute

	defaultMaxTTL = 365 * 24 * time.Hour
)

var encoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

var (
	// ErrInvalid covers every token that was never issued. It does not say what was wrong with it.
	ErrInvalid = errors.New("invalid service token")
	// ErrExpired and ErrRevoked are returned only to a caller who holds the real token.
	ErrExpired = errors.New("the service token has expired")
	ErrRevoked = errors.New("the service token has been revoked")
	// ErrForbidden means the caller may not manage this token.
	ErrForbidden = errors.New("only an admin of every account a token covers may manage it")
	// ErrUnavailable means the store could not answer, so the token could not be checked.
	ErrUnavailable = errors.New("service tokens cannot be checked right now")

	// ErrNotFound and ErrExists are what a Store returns.
	ErrNotFound = errors.New("no such service token")
	ErrExists   = errors.New("a service token with this name already exists")
)

// Record is what is kept about a token.
type Record struct {
	ID         string
	Name       string
	Hash       [sha256.Size]byte
	Role       identity.Role
	Accounts   []string
	CreatedBy  string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastUsedAt time.Time // zero if never used; up to a minute behind
	RevokedAt  time.Time // zero unless revoked
	RevokedBy  string
}

// Store keeps records. Times are arguments so that replicas applying the same command agree.
type Store interface {
	// Create adds a record. It returns ErrExists if the ID is taken, or if the name belongs to a
	// token that is neither revoked nor expired at r.CreatedAt.
	Create(ctx context.Context, r Record) error
	// Get returns ErrNotFound if there is no such record. Revocation is only as quick as this is up
	// to date.
	Get(ctx context.Context, id string) (Record, error)
	List(ctx context.Context) ([]Record, error)
	// Revoke is final and may be repeated; the first time is kept.
	Revoke(ctx context.Context, id, by string, at time.Time) error
	// Touch records a use. It runs during a request, so it should not wait for long.
	Touch(ctx context.Context, id string, at time.Time) error
}

// Options adjust a Service. The zero value is ready to use.
type Options struct {
	// MaxTTL is the longest lifetime allowed; one year by default.
	MaxTTL time.Duration
	Now    func() time.Time
}

// Service issues and checks tokens.
type Service struct {
	store  Store
	maxTTL time.Duration
	now    func() time.Time

	mu      sync.Mutex
	touched map[string]time.Time
}

// New returns a Service on top of store.
func New(store Store, opts Options) *Service {
	s := &Service{store: store, maxTTL: opts.MaxTTL, now: opts.Now, touched: map[string]time.Time{}}
	if s.maxTTL <= 0 {
		s.maxTTL = defaultMaxTTL
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s
}

// IsToken reports whether a bearer value claims to be a service token. It says nothing about validity.
func IsToken(s string) bool { return strings.HasPrefix(s, Prefix) }

// CreateRequest describes a new token.
type CreateRequest struct {
	Name     string
	Role     identity.Role
	Accounts []string // empty for a worker, identity.AllAccounts for the whole cluster
	TTL      time.Duration
}

// Create issues a token. The returned string is the only copy there will ever be.
func (s *Service) Create(ctx context.Context, by *identity.Identity, r CreateRequest) (string, Record, error) {
	grants, err := identity.NewGrants(r.Role, r.Accounts)
	if err != nil {
		return "", Record{}, err
	}
	// Checked here and not only per RPC: otherwise an admin of one account could make themselves a
	// token for the whole cluster.
	if !manages(by, grants) {
		return "", Record{}, ErrForbidden
	}
	if err := identity.CheckUserName(r.Name); err != nil {
		return "", Record{}, err
	}
	if r.TTL <= 0 || r.TTL > s.maxTTL {
		return "", Record{}, fmt.Errorf("a service token needs a lifetime of at most %s", s.maxTTL)
	}

	var id [idLen / 2]byte
	var secret [32]byte
	rand.Read(id[:])     //nolint:errcheck // never fails; it ends the process instead
	rand.Read(secret[:]) //nolint:errcheck // likewise
	raw := Prefix + hex.EncodeToString(id[:]) + "_" + encoding.EncodeToString(secret[:])

	now := s.now()
	rec := Record{
		ID: hex.EncodeToString(id[:]), Name: r.Name, Hash: sha256.Sum256([]byte(raw)),
		Role: r.Role, Accounts: append([]string(nil), r.Accounts...),
		CreatedBy: by.Name, CreatedAt: now, ExpiresAt: now.Add(r.TTL),
	}
	if err := s.store.Create(ctx, rec); err != nil {
		return "", Record{}, err
	}
	rec.Accounts = append([]string(nil), rec.Accounts...)
	return raw, rec, nil
}

// Verify returns the caller a token stands for. It asks the store every time, so a revoked token
// stops working with the next request.
func (s *Service) Verify(ctx context.Context, raw string) (*identity.Identity, error) {
	if len(raw) != tokenLen || !IsToken(raw) || raw[len(Prefix)+idLen] != '_' {
		return nil, ErrInvalid
	}
	rec, err := s.store.Get(ctx, raw[len(Prefix):len(Prefix)+idLen])
	known := err == nil
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	// An unknown ID is compared too, against zeros, so both cases take the same time here.
	hash := sha256.Sum256([]byte(raw))
	if subtle.ConstantTimeCompare(hash[:], rec.Hash[:]) != 1 || !known {
		return nil, ErrInvalid
	}
	now := s.now()
	if !rec.RevokedAt.IsZero() {
		return nil, ErrRevoked
	}
	if !now.Before(rec.ExpiresAt) {
		return nil, ErrExpired
	}
	grants, err := identity.NewGrants(rec.Role, rec.Accounts)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	s.touch(ctx, rec.ID, now)
	return &identity.Identity{
		Name: identity.ServicePrefix + rec.Name, Subject: rec.ID, Grants: grants, Expires: rec.ExpiresAt,
	}, nil
}

// touch records a use at most once per touchEvery. A failure is ignored: bookkeeping must not stop a
// valid request.
func (s *Service) touch(ctx context.Context, id string, now time.Time) {
	s.mu.Lock()
	last, seen := s.touched[id]
	due := !seen || now.Sub(last) >= touchEvery
	if due {
		s.touched[id] = now
	}
	s.mu.Unlock()
	if due {
		_ = s.store.Touch(ctx, id, now)
	}
}

// List returns every record, including expired and revoked ones.
func (s *Service) List(ctx context.Context) ([]Record, error) { return s.store.List(ctx) }

// Revoke ends a token at once. Revoking it again changes nothing.
func (s *Service) Revoke(ctx context.Context, by *identity.Identity, id string) error {
	rec, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	grants, err := identity.NewGrants(rec.Role, rec.Accounts)
	if err != nil {
		return err
	}
	if !manages(by, grants) {
		return ErrForbidden
	}
	if err := s.store.Revoke(ctx, id, by.Name, s.now()); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.touched, id)
	s.mu.Unlock()
	return nil
}

func manages(by *identity.Identity, grants []identity.Grant) bool {
	for _, g := range grants {
		if !by.Has(identity.RoleAdmin, g.Account) {
			return false
		}
	}
	return true
}
