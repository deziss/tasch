package config

import (
	"path/filepath"
	"testing"
)

// TestCanonicalNodeName is the contract every per-node map in the cluster depends on.
//
// The case that motivated it: a Windows worker's os.Hostname() is the NETBIOS name in upper case,
// while Linux reports lower case, so the same machine reached the cordon registry, the dispatch
// bus and the resource tracker under two spellings on a mixed-OS cluster.
func TestCanonicalNodeName(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"DESKTOP-7F3K2LM", "desktop-7f3k2lm"},
		{"worker1.example.com", "worker1.example.com"},
		{"WORKER1.EXAMPLE.COM", "worker1.example.com"},
		{"worker1.example.com.", "worker1.example.com"},
		{"  GPU-SERVER-10  ", "gpu-server-10"},
		{"", ""},
		{"MIXEDcase", "mixedcase"},
		// Only the trailing dot is stripped; a name whose interior legitimately contains one
		// keeps it.
		{"host.example.com.", "host.example.com"},
		{"a..b", "a..b"},
	}
	for _, tc := range cases {
		if got := CanonicalNodeName(tc.in); got != tc.want {
			t.Errorf("CanonicalNodeName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestLoadConfigCanonicalisesNodeName pins the decision that normalisation happens once, when the
// config is read, rather than at each of the dozen places a node name becomes a map key.
func TestLoadConfigCanonicalisesNodeName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := DefaultConfig()
	cfg.NodeName = "WIN-NODE-01"
	if err := SaveConfig(path, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.NodeName != "win-node-01" {
		t.Errorf("NodeName = %q, want the canonical lower-case form", got.NodeName)
	}
}
