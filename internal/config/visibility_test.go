package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobVisibility(t *testing.T) {
	if got := DefaultConfig().JobVisibility; got != JobVisibilityOwn {
		t.Errorf("default = %q, want %q", got, JobVisibilityOwn)
	}
	for value, ok := range map[string]bool{"own": true, "account": true, "all": false, "Account": false, `""`: false} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte("job_visibility: "+value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err == nil {
			err = cfg.Validate()
		}
		if ok && err != nil {
			t.Errorf("%s refused: %v", value, err)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "job_visibility")) {
			t.Errorf("%s: error = %v, want one naming job_visibility", value, err)
		}
	}
}
