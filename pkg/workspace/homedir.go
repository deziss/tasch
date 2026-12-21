package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var validOwnerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

// HomeManager manages per-user persistent home directories on the host.
//
// Persistent home directories outlive individual workspace containers so user code,
// virtual environments, git config, and notebooks survive stop/delete/recreate cycles.
type HomeManager struct {
	baseDir string
}

// NewHomeManager creates a HomeManager rooted at baseDir.
func NewHomeManager(baseDir string) (*HomeManager, error) {
	cleaned := filepath.Clean(baseDir)
	if cleaned == "" || cleaned == "." {
		return nil, fmt.Errorf("home base directory must not be empty")
	}
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return nil, fmt.Errorf("resolve home base dir: %w", err)
	}
	return &HomeManager{baseDir: abs}, nil
}

// BaseDir returns the resolved root directory for persistent user homes.
func (h *HomeManager) BaseDir() string {
	return h.baseDir
}

// ValidateOwner checks that an owner name is safe for use as a directory and Unix username.
func ValidateOwner(owner string) error {
	if !validOwnerName.MatchString(owner) || strings.Contains(owner, "..") {
		return fmt.Errorf("invalid workspace owner %q: must match %s", owner, validOwnerName.String())
	}
	return nil
}

// PathFor returns the host path for owner's persistent home directory without creating it.
func (h *HomeManager) PathFor(owner string) (string, error) {
	if err := ValidateOwner(owner); err != nil {
		return "", err
	}
	target := filepath.Join(h.baseDir, owner)
	rel, err := filepath.Rel(h.baseDir, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("owner %q resolves outside home base directory", owner)
	}
	return target, nil
}

// EnsureHome creates the persistent home directory for owner if it does not exist.
func (h *HomeManager) EnsureHome(owner string) (string, error) {
	dir, err := h.PathFor(owner)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("create persistent home for %q: %w", owner, err)
	}
	return dir, nil
}

// PurgeHome permanently deletes owner's persistent home directory.
// Normal workspace cleanup must NOT call this; it is reserved for explicit user/admin purge.
func (h *HomeManager) PurgeHome(owner string) error {
	dir, err := h.PathFor(owner)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("purge persistent home for %q: %w", owner, err)
	}
	return nil
}
