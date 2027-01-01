package config

import "testing"

func TestValidateChecksWorkspaceSettings(t *testing.T) {
	for name, edit := range map[string]func(*WorkspaceConfig){
		"host name":         func(w *WorkspaceConfig) { w.HostAddress = "node1.example" },
		"reversed ports":    func(w *WorkspaceConfig) { w.JupyterPortStart, w.JupyterPortEnd = 9000, 8000 },
		"port too large":    func(w *WorkspaceConfig) { w.VSCodePortEnd = 70000 },
		"overlapping ports": func(w *WorkspaceConfig) { w.VSCodePortStart, w.VSCodePortEnd = 8900, 9000 },
		"negative ttl":      func(w *WorkspaceConfig) { w.DefaultTTLSeconds = -1 },
		"negative limit":    func(w *WorkspaceConfig) { w.MaxCPUs = -1 },
	} {
		cfg := DefaultConfig()
		edit(&cfg.Workspace)
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s: a disabled workspace section stopped the start: %v", name, err)
		}
		cfg.Workspace.Enabled = true
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}

	cfg := DefaultConfig()
	cfg.Workspace.Enabled = true
	if err := cfg.Validate(); err != nil {
		t.Errorf("the defaults are invalid: %v", err)
	}
	if w := cfg.Workspace; w.MaxGPUs <= 0 || w.MaxCPUs <= 0 || w.MaxMemoryMB <= 0 {
		t.Errorf("the defaults set no ceilings: %+v", w)
	}
}

// The workspace API listens on api.bind even when the scheduler API is off.
func TestValidateChecksTheListenerWhenOnlyWorkspacesUseIt(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Workspace.Enabled = true
	cfg.API.TLS = true
	if err := cfg.Validate(); err == nil {
		t.Error("api.tls without tls.enabled was accepted, so tokens would travel in cleartext")
	}
}
