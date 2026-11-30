package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeCfg writes a config file in a temp dir and returns its path.
func writeCfg(t *testing.T, body string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	return path
}

const refCfg = "role: worker\nnode_name: w1\nmaster_addr: master01\nclient_token: dpapi:master01\n"

func TestLoadConfigResolvesSecretRef(t *testing.T) {
	path := writeCfg(t, refCfg)

	var seen []string
	RegisterSecretResolver(func(ref string) (string, error) {
		seen = append(seen, ref)

		return "token-from-store", nil
	})
	t.Cleanup(func() { RegisterSecretResolver(nil) })

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	if cfg.ClientToken != "token-from-store" {
		t.Errorf("ClientToken = %q, want the resolved value", cfg.ClientToken)
	}
	if len(seen) != 1 || seen[0] != "dpapi:master01" {
		t.Errorf("resolver saw %v, want [dpapi:master01]", seen)
	}

	if source, ref := cfg.TokenStorage(); source != TokenStore || ref != "dpapi:master01" {
		t.Errorf("TokenStorage() = (%v, %q), want the store and the reference it came from", source, ref)
	}
}

func TestLoadConfigReportsUnresolvableSecret(t *testing.T) {
	path := writeCfg(t, refCfg)

	RegisterSecretResolver(func(string) (string, error) {
		return "", os.ErrNotExist
	})
	t.Cleanup(func() { RegisterSecretResolver(nil) })

	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("LoadConfig succeeded with an unreadable token; the node would then connect with no credential")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error should name the config file, got %v", err)
	}
}

func TestLoadConfigWithoutResolver(t *testing.T) {
	path := writeCfg(t, refCfg)

	RegisterSecretResolver(nil)

	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("LoadConfig succeeded although no resolver is installed")
	}
	if !strings.Contains(err.Error(), "tasch token set") {
		t.Errorf("error should say how to fix it, got %v", err)
	}
}

func TestLoadConfigLeavesPlainTokenAlone(t *testing.T) {
	path := writeCfg(t, "role: worker\nnode_name: w1\nmaster_addr: master01\nclient_token: inline-secret\n")

	called := false
	RegisterSecretResolver(func(string) (string, error) {
		called = true

		return "", nil
	})
	t.Cleanup(func() { RegisterSecretResolver(nil) })

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ClientToken != "inline-secret" {
		t.Errorf("ClientToken = %q, want it unchanged", cfg.ClientToken)
	}
	if called {
		t.Error("the resolver ran for a plain token")
	}

	if source, _ := cfg.TokenStorage(); source != TokenFile {
		t.Errorf("TokenStorage() = %v, want plaintext-in-file so `token status` can advise moving it", source)
	}
}

func TestTokenStorageNone(t *testing.T) {
	cfg := DefaultConfig()

	if source, ref := cfg.TokenStorage(); source != TokenNone || ref != "" {
		t.Errorf("TokenStorage() = (%v, %q), want (not set, \"\")", source, ref)
	}
}
