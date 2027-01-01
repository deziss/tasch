package oidc

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/deziss/tasch/internal/secret"
)

// refreshBefore is how much life a token needs to be used as it is.
const refreshBefore = time.Minute

// Sessions keeps sign-ins on disk, one per cluster, readable only by the person: encrypted with DPAPI
// on Windows, mode 0600 elsewhere.
type Sessions struct{ dir string }

// NewSessions uses dir, or the person's own configuration directory if dir is empty. That is not the
// node's state directory, which on a worker belongs to the service.
func NewSessions(dir string) (*Sessions, error) {
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(base, "tasch", "sessions")
	}
	return &Sessions{dir: dir}, nil
}

// path hashes the cluster's name, which may hold characters a file name cannot.
func (s *Sessions) path(cluster string) string {
	sum := sha256.Sum256([]byte(cluster))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:16]))
}

// Save stores the session for a cluster, replacing any other.
func (s *Sessions) Save(cluster string, session *Session) error {
	data, err := json.Marshal(session)
	if err != nil {
		return err
	}
	return secret.WriteFile(s.path(cluster), data)
}

// Load returns the stored session, or ErrLoginRequired if there is none.
func (s *Sessions) Load(cluster string) (*Session, error) {
	data, err := secret.ReadFile(s.path(cluster))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrLoginRequired
	}
	if err != nil {
		return nil, err
	}
	var session Session
	if err := json.Unmarshal(data, &session); err != nil {
		return nil, fmt.Errorf("the stored sign-in is damaged; run `tasch login`: %w", err)
	}
	return &session, nil
}

// Delete signs out on this machine. The provider is not told.
func (s *Sessions) Delete(cluster string) error {
	if err := os.Remove(s.path(cluster)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Fresh returns a session that is valid for at least a moment, refreshing it if necessary. A lock
// makes commands that run at the same time take turns: many providers end the whole sign-in when a
// refresh token is used twice.
func (s *Sessions) Fresh(ctx context.Context, cluster string, c *Client) (*Session, error) {
	usable := func(session *Session, margin time.Duration) bool {
		return session.Issuer == c.cfg.Issuer && session.ClientID == c.cfg.ClientID &&
			c.p.now().Add(margin).Before(session.Expires)
	}
	session, err := s.Load(cluster)
	if err != nil || usable(session, refreshBefore) {
		return session, err
	}
	unlock, err := lockFile(ctx, s.path(cluster)+".lock")
	if err != nil {
		return nil, fmt.Errorf("waiting for another tasch command: %w", err)
	}
	defer unlock()
	if session, err = s.Load(cluster); err != nil || usable(session, refreshBefore) {
		return session, err
	}
	renewed, err := c.Refresh(ctx, session)
	if err != nil {
		if usable(session, 0) {
			return session, nil
		}
		return nil, err
	}
	if err := s.Save(cluster, renewed); err != nil {
		return nil, err
	}
	return renewed, nil
}

// lockFile waits for an exclusive lock. The system releases it if the process dies.
func lockFile(ctx context.Context, path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		ok, err := tryLock(f)
		if ok {
			return func() { _ = f.Close() }, nil // closing releases it
		}
		if err == nil {
			select {
			case <-time.After(50 * time.Millisecond):
				continue
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		_ = f.Close()
		return nil, err
	}
}
