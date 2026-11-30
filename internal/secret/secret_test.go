package secret

import (
	"bytes"
	"errors"
	"os"
	"runtime"
	"strings"
	"testing"
)

// useTempState points the state directory at a temp dir so tests never touch a real one.
func useTempState(t *testing.T) {
	t.Helper()

	dir := t.TempDir()
	t.Setenv("TASCH_DATA_DIR", dir)
}

func TestStoreAndResolve(t *testing.T) {
	useTempState(t)

	const token = "s3cr3t-token-value"

	ref, err := Store("master01", token)
	if err != nil {
		t.Fatalf("Store: %v", err)
	}

	if ref != "dpapi:master01" {
		t.Errorf("ref = %q, want dpapi:master01", ref)
	}

	got, err := Resolve(ref)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != token {
		t.Errorf("Resolve = %q, want %q", got, token)
	}
}

func TestStoredFileIsNotTheConfigFile(t *testing.T) {
	useTempState(t)

	const token = "s3cr3t-token-value"

	if _, err := Store("master01", token); err != nil {
		t.Fatalf("Store: %v", err)
	}

	blob, err := os.ReadFile(Locate("master01"))
	if err != nil {
		t.Fatalf("reading the stored file: %v", err)
	}

	if runtime.GOOS == "windows" {
		// DPAPI: the value must be unreadable without CryptUnprotectData.
		if bytes.Contains(blob, []byte(token)) {
			t.Error("the token appears verbatim in the DPAPI blob")
		}

		return
	}

	// Elsewhere there is no OS-level protection available, so the guarantee is the file mode, and the
	// claim worth testing is that the value is confined to its own 0600 file rather than sitting in a
	// config an operator backs up or commits. See protect_other.go for why it is not encrypted.
	if info, err := os.Stat(Locate("master01")); err != nil {
		t.Fatalf("stat: %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("stored secret mode = %o, want 0600", perm)
	}
}

func TestResolvePassesThroughPlainValues(t *testing.T) {
	useTempState(t)

	// Older deployments, and anyone who sets client_token by hand, keep working untouched.
	got, err := Resolve("inline-token")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != "inline-token" {
		t.Errorf("Resolve = %q, want the value unchanged", got)
	}
}

func TestResolveMissingSecret(t *testing.T) {
	useTempState(t)

	_, err := Resolve("dpapi:absent")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want one wrapping ErrNotFound", err)
	}

	// The message has to say what to do, because this is the state a copied config lands in.
	if msg := err.Error(); !strings.Contains(msg, "tasch setup") || !strings.Contains(msg, "TASCH_AUTH_TOKEN") {
		t.Errorf("error should name a fix, got:\n%s", msg)
	}
}

func TestResolveMalformedRef(t *testing.T) {
	useTempState(t)

	for _, ref := range []string{"dpapi:", "dpapi:..", `dpapi:..\evil`, "dpapi:tasch/absent", "dpapi:a/b"} {
		if _, err := Resolve(ref); err == nil {
			t.Errorf("Resolve(%q) succeeded, want an error", ref)
		}
	}
}

func TestRef(t *testing.T) {
	ref := Ref("master01")
	if ref != "dpapi:master01" {
		t.Errorf("Ref(master01) = %q, want dpapi:master01", ref)
	}
	if !IsRef(ref) {
		t.Error("IsRef does not recognise the form Ref produces")
	}
	if IsRef("inline-token") {
		t.Error("IsRef matched a plain value")
	}
}

func TestStoreRejectsJunk(t *testing.T) {
	useTempState(t)

	if _, err := Store("master01", ""); err == nil {
		t.Error("Store of an empty value succeeded; a typo would silently break auth")
	}
	if _, err := Store("master01", "dpapi:other"); err == nil {
		t.Error("Store of a reference succeeded; that would store a pointer to a pointer")
	}
}
