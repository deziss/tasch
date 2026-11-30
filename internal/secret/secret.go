// Package secret stores the credentials a node presents to its cluster.
//
// Before this package the client token lived in config.yaml as plaintext, which on a shared Windows
// PC or a kiosk is a credential leak: anyone who can read the file, a backup of it, or a support
// bundle has the token. Here the config file keeps only a reference ("dpapi:master01") and the
// value lives in its own file in the state directory, protected per platform - DPAPI scoped to the
// current user on Windows, and file permissions elsewhere.
package secret

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/deziss/tasch/internal/config"
)

const (
	// refPrefix marks a config value that references a stored secret rather than containing it.
	// The spelling comes from the Windows mechanism that protects it there; it is used on every
	// platform because what differs is how the value is protected, which is a property of the
	// machine, not of the config. The config package owns the constant, since it must recognise the
	// marker while parsing and importing this package would be a cycle.
	refPrefix = config.SecretRefPrefix

	// secretsSubdir is the state-directory child holding the protected values.
	secretsSubdir = "secrets"
)

// Install wires this store into the config loader, so that a client_token written as a reference is
// transparently resolved on every load. The CLI binary calls this once at startup.
func Install() {
	config.RegisterSecretResolver(Resolve)
}

// ErrNotFound is returned when a referenced secret is missing from this machine.
var ErrNotFound = errors.New("secret not found")

// HostOf returns the host part of a master address, tolerating a URL or IPv6 form. Used to name a
// stored token after the master it belongs to.
func HostOf(addr string) string {
	s := strings.TrimSpace(addr)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[:i]
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		return strings.Trim(host, "[]")
	}

	return strings.Trim(s, "[]")
}

// Ref builds the reference a config file stores for a secret, e.g. "dpapi:master01".
//
// The name is deliberately not namespaced with a directory: it becomes a filename inside the secrets
// directory, and any separator would either be rejected by nameOf or make the reference resolve to a
// nested path that a copied config could point outside its intended file.
func Ref(name string) string {
	return refPrefix + name
}

// IsRef reports whether value is a reference to a stored secret rather than a secret itself.
func IsRef(value string) bool {
	return strings.HasPrefix(value, refPrefix)
}

// nameOf extracts the secret name from a reference.
func nameOf(ref string) (string, error) {
	if !IsRef(ref) {
		return "", fmt.Errorf("%q is not a secret reference", ref)
	}
	name := strings.TrimPrefix(ref, refPrefix)
	// The name becomes a filename, so it must not escape the secrets directory.
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("malformed secret reference %q", ref)
	}
	return name, nil
}

// path is where this machine keeps the value behind name.
func path(name string) (string, error) {
	dir, err := config.StateSubdir(secretsSubdir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// Store persists value under name and returns the reference to put in the config file.
func Store(name, value string) (string, error) {
	if value == "" {
		return "", fmt.Errorf("refusing to store an empty secret %q", name)
	}
	if IsRef(value) {
		return "", fmt.Errorf("refusing to store %q as a secret: it looks like a reference", value)
	}

	p, err := path(name)
	if err != nil {
		return "", err
	}

	blob, err := protect([]byte(value))
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(p, blob, 0o600); err != nil {
		return "", fmt.Errorf("cannot write the secret store %s: %w", p, err)
	}
	return Ref(name), nil
}

// Resolve returns the value behind ref. Plain values pass through unchanged, which is what makes it
// safe to call on every config load and for any token, stored or typed into the file.
func Resolve(ref string) (string, error) {
	if !IsRef(ref) {
		return ref, nil
	}
	name, err := nameOf(ref)
	if err != nil {
		return "", err
	}

	p, err := path(name)
	if err != nil {
		return "", err
	}
	blob, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %s was stored on a different machine or account than this one.\n"+
				"Set the token again with `tasch setup`, or export TASCH_AUTH_TOKEN", ErrNotFound, ref)
		}
		return "", fmt.Errorf("cannot read the secret store %s: %w", p, err)
	}

	value, err := unprotect(blob)
	if err != nil {
		return "", fmt.Errorf("cannot decrypt %s: %w\n"+
			"On Windows this usually means the service account differs from the user who stored it;\n"+
			"export TASCH_AUTH_TOKEN in the service environment instead", ref, err)
	}
	return string(value), nil
}

// NameForAddress picks the name a cluster's token is stored under: the master's host, so a node that
// fails over between masters of one cluster keeps working with the single token it was given.
func NameForAddress(addrs []string) string {
	if len(addrs) == 0 {
		return "cluster"
	}

	host := HostOf(addrs[0])
	if host == "" {
		return "cluster"
	}

	return host
}

// Locate returns the file holding name's value, for display. It does not create directories.
func Locate(name string) string {
	dir, err := config.StateSubdir(secretsSubdir)
	if err != nil {
		return "(state directory unavailable)"
	}

	return filepath.Join(dir, name)
}

// Delete removes a stored secret. A missing secret is not an error, so callers can clean up
// unconditionally.
func Delete(name string) error {
	p, err := path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
