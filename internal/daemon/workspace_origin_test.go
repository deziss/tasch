package daemon

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/workspace"
)

// With authentication off, any web page the operator visits could otherwise create containers:
// a cross-origin POST with a plain content type needs no preflight.
func TestWorkspaceRoutesRefuseOtherOrigins(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.API.CORSOrigins = []string{"https://console.example"}
	authn, err := auth.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	homes, err := workspace.NewHomeManager(filepath.Join(t.TempDir(), "homes"))
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := workspace.NewManager(workspace.ManagerConfig{}, workspace.NewImageCatalog(nil, "base", false), homes, &fakeRuntime{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerWorkspaceRoutes(mux, mgr, authn, cfg.API.CORSOrigins)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for origin, want := range map[string]int{
		"https://evil.example":    http.StatusForbidden,
		"https://console.example": http.StatusCreated,
		"":                        http.StatusCreated, // the CLI
	} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/workspaces", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "text/plain")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("origin %q: status %d, want %d", origin, resp.StatusCode, want)
		}
	}
}
