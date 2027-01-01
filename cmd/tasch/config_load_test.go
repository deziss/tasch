package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadConfigUsesDefaultsOnlyWhenThereIsNoFile(t *testing.T) {
	cfg, found, err := readConfig(filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil || found || cfg == nil {
		t.Fatalf("missing file: cfg = %v, found = %v, err = %v; want defaults", cfg, found, err)
	}
}

// TestReadConfigFailsClosed: any load error used to be swallowed and replaced by the defaults,
// which have authentication off. A typo in the file therefore opened the cluster.
func TestReadConfigFailsClosed(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"syntax error": "auth:\n  enabled: true\n bad indent: [\n",
		"unknown key":  "auth:\n  enabled: true\n  principles: []\n",
		"lost secret":  "client_token: \"dpapi:nothing-stored\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			if cfg, _, err := readConfig(path); err == nil {
				t.Errorf("a broken config loaded as %+v", cfg.Auth)
			}
		})
	}

	t.Run("unreadable", func(t *testing.T) {
		// A directory exists but cannot be read as a file, for root as well as anyone else.
		if _, _, err := readConfig(dir); err == nil {
			t.Error("an unreadable config was replaced by defaults")
		}
	})
}
