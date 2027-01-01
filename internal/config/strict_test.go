package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestLoadConfigRejectsUnknownKeys: a misspelled key was ignored, so `auth: {enable: true}` loaded
// cleanly, passed validation, and ran a cluster with authentication off.
func TestLoadConfigRejectsUnknownKeys(t *testing.T) {
	for name, body := range map[string]string{
		"nested":    "role: both\nauth:\n  enable: true\n",
		"top level": "role: both\nsandbx:\n  mode: strict\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadConfig(writeConfig(t, body))
			if err == nil {
				t.Fatal("a config with a misspelled key was accepted")
			}
			if !strings.Contains(err.Error(), "line 3") && !strings.Contains(err.Error(), "line 2") {
				t.Errorf("the error does not say where the key is: %v", err)
			}
		})
	}
}

func TestLoadConfigAcceptsAnEmptyFile(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, "# nothing set yet\n"))
	if err != nil {
		t.Fatalf("an empty config should mean defaults: %v", err)
	}
	if cfg.Ports.GRPC != DefaultConfig().Ports.GRPC {
		t.Errorf("grpc port = %d, want the default", cfg.Ports.GRPC)
	}
}

func TestLoadConfigReportsAMissingFileAsNotExist(t *testing.T) {
	_, err := LoadConfig(filepath.Join(t.TempDir(), "absent.yaml"))
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want one that matches fs.ErrNotExist", err)
	}
}

// TestShippedAndDocumentedConfigsLoad keeps strict parsing honest: every config this repository
// ships or tells an operator to write has to be accepted by it.
func TestShippedAndDocumentedConfigsLoad(t *testing.T) {
	root := filepath.Join("..", "..")
	shipped, err := filepath.Glob(filepath.Join(root, "configs", "*.yaml"))
	if err != nil || len(shipped) == 0 {
		t.Fatalf("no shipped configs found (%v)", err)
	}
	for _, path := range shipped {
		if _, err := LoadConfig(path); err != nil {
			t.Errorf("%v", err)
		}
	}

	docs, _ := filepath.Glob(filepath.Join(root, "docs", "*.md"))
	docs = append(docs, filepath.Join(root, "README.md"), filepath.Join(root, "SECURITY.md"))
	fence := regexp.MustCompile("(?ms)^```yaml\n(.*?)^```")
	blocks := 0
	for _, doc := range docs {
		text, err := os.ReadFile(doc)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range fence.FindAllStringSubmatchIndex(string(text), -1) {
			blocks++
			line := 1 + strings.Count(string(text[:m[2]]), "\n")
			if _, err := LoadConfig(writeConfig(t, string(text[m[2]:m[3]]))); err != nil {
				t.Errorf("%s:%d: the documented config does not load: %v", filepath.Base(doc), line, err)
			}
		}
	}
	if blocks == 0 {
		t.Error("no documented configs were checked")
	}
}

func TestSavedConfigLoadsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := SaveConfig(path, DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Errorf("a config written by `tasch setup` does not load: %v", err)
	}
}

// TestValidateRejectsAPITLSWithoutTLS: api.tls alone served plaintext HTTP without saying so.
func TestValidateRejectsAPITLSWithoutTLS(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Role = "both"
	cfg.API.Enabled = true
	cfg.API.TLS = true
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "tls.enabled") {
		t.Errorf("err = %v, want one naming tls.enabled", err)
	}
}

func TestValidateRejectsPassingTaschVariables(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Role = "worker"
	cfg.PassEnv = []string{"HF_HOME"}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("an ordinary pass_env entry was rejected: %v", err)
	}
	cfg.PassEnv = []string{"TASCH_AUTH_TOKEN"}
	if err := cfg.Validate(); err == nil {
		t.Error("pass_env accepted the worker's own token")
	}
}
