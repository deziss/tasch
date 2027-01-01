package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/workspace"
)

type fakeRuntime struct{}

func (f *fakeRuntime) RunContainer(_ context.Context, _ workspace.RunSpec) (string, error) {
	return "ctr-test", nil
}
func (f *fakeRuntime) StartContainer(_ context.Context, _ string) error { return nil }
func (f *fakeRuntime) StopContainer(_ context.Context, _ string, _ time.Duration) error {
	return nil
}
func (f *fakeRuntime) RemoveContainer(_ context.Context, _ string, _ bool) error { return nil }
func (f *fakeRuntime) InspectContainer(_ context.Context, id string) (*workspace.ContainerInfo, error) {
	return &workspace.ContainerInfo{ID: id, Running: true}, nil
}
func (f *fakeRuntime) Exec(_ context.Context, _ string, _ []string, _ map[string]string, _ bool) (*workspace.ExecResult, error) {
	return &workspace.ExecResult{ExitCode: 0}, nil
}
func (f *fakeRuntime) Logs(_ context.Context, _ string, _ int) (string, error) { return "", nil }

func TestWorkspaceHTTPAuthAndLifecycle(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Auth.Enabled = true
	cfg.Auth.Principals = []config.Principal{
		{Name: "alice", Role: "user", Token: "alice-tok"},
		{Name: "bob", Role: "user", Token: "bob-tok"},
		{Name: "admin", Role: "admin", Token: "admin-tok"},
	}
	authn, err := auth.New(cfg)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}

	hm, err := workspace.NewHomeManager(filepath.Join(t.TempDir(), "homes"))
	if err != nil {
		t.Fatalf("NewHomeManager: %v", err)
	}
	mgr, err := workspace.NewManager(workspace.ManagerConfig{NodeName: "n1"}, workspace.NewImageCatalog(nil, "base", false), hm, &fakeRuntime{}, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	mux := http.NewServeMux()
	registerWorkspaceRoutes(mux, mgr, authn, nil)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// Unauthenticated request rejected.
	resp, err := http.Get(ts.URL + "/api/v1/workspaces")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %v, err=%v", resp, err)
	}
	_ = resp.Body.Close()

	// Alice creates a workspace with JupyterLab enabled.
	body, _ := json.Marshal(workspace.CreateRequest{Name: "nb", EnableJupyter: true})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/workspaces", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer alice-tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %v, err=%v", resp, err)
	}
	var created workspace.Workspace
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()

	// Bob cannot view Alice's workspace.
	req2, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/workspaces/"+created.ID, nil)
	req2.Header.Set("Authorization", "Bearer bob-tok")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil || resp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for Bob accessing Alice's workspace, got %v, err=%v", resp2, err)
	}
	_ = resp2.Body.Close()

	// Admin can clean up.
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/workspaces/cleanup", nil)
	req3.Header.Set("Authorization", "Bearer admin-tok")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil || resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for admin cleanup, got %v, err=%v", resp3, err)
	}
	_ = resp3.Body.Close()
}
