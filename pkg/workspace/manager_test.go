package workspace

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockRuntime struct {
	mu         sync.Mutex
	containers map[string]RunSpec
	running    map[string]bool
	execCalls  [][]string
	seq        int
}

func newMockRuntime() *mockRuntime {
	return &mockRuntime{
		containers: make(map[string]RunSpec),
		running:    make(map[string]bool),
	}
}

func (m *mockRuntime) RunContainer(_ context.Context, spec RunSpec) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	id := "ctr-" + string(rune('a'+m.seq))
	m.containers[id] = spec
	m.running[id] = true
	return id, nil
}

func (m *mockRuntime) StartContainer(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running[id] = true
	return nil
}

func (m *mockRuntime) StopContainer(_ context.Context, id string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.running[id] = false
	return nil
}

func (m *mockRuntime) RemoveContainer(_ context.Context, id string, _ bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.containers, id)
	delete(m.running, id)
	return nil
}

func (m *mockRuntime) InspectContainer(_ context.Context, id string) (*ContainerInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return &ContainerInfo{ID: id, Running: m.running[id]}, nil
}

func (m *mockRuntime) Exec(_ context.Context, _ string, cmd []string, _ map[string]string, _ bool) (*ExecResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.execCalls = append(m.execCalls, cmd)
	return &ExecResult{ExitCode: 0}, nil
}

func (m *mockRuntime) Logs(_ context.Context, _ string, _ int) (string, error) {
	return "", nil
}

type memStore struct {
	mu         sync.Mutex
	workspaces map[string]*Workspace
	userEnv    map[string]map[string]string
}

func newMemStore() *memStore {
	return &memStore{
		workspaces: make(map[string]*Workspace),
		userEnv:    make(map[string]map[string]string),
	}
}

func (s *memStore) SaveWorkspace(ws *Workspace) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workspaces[ws.ID] = cloneWorkspace(ws)
	return nil
}

func (s *memStore) DeleteWorkspace(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.workspaces, id)
	return nil
}

func (s *memStore) LoadWorkspaces() ([]*Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Workspace, 0, len(s.workspaces))
	for _, ws := range s.workspaces {
		out = append(out, cloneWorkspace(ws))
	}
	return out, nil
}

func (s *memStore) SaveUserEnv(owner string, env map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.userEnv[owner] = copyMap(env)
	return nil
}

func (s *memStore) LoadUserEnv() (map[string]map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]map[string]string, len(s.userEnv))
	for k, v := range s.userEnv {
		out[k] = copyMap(v)
	}
	return out, nil
}

func TestImageCatalogSelection(t *testing.T) {
	cat := NewImageCatalog(nil, "base", false)
	spec, err := cat.Resolve("")
	if err != nil || spec.DockerImage != "ubuntu:24.04" {
		t.Fatalf("expected default base image, got %+v, err=%v", spec, err)
	}

	spec, err = cat.Resolve("pytorch")
	if err != nil || spec.DockerImage != "nvcr.io/nvidia/pytorch:24.09-py3" {
		t.Fatalf("expected pytorch alias, got %+v, err=%v", spec, err)
	}

	if _, err := cat.Resolve("evil.io/custom:latest"); err == nil {
		t.Fatal("expected custom image to be rejected when allowCustomImages=false")
	}

	customCat := NewImageCatalog(nil, "base", true)
	if _, err := customCat.Resolve("evil.io/custom:latest;rm -rf /"); err == nil {
		t.Fatal("expected shell metacharacters in image ref to be rejected")
	}
	spec, err = customCat.Resolve("ghcr.io/team/ml:v1.2")
	if err != nil || spec.DockerImage != "ghcr.io/team/ml:v1.2" {
		t.Fatalf("expected valid custom image, got %+v, err=%v", spec, err)
	}
}

func TestHomeManagerPathTraversalRejected(t *testing.T) {
	hm, err := NewHomeManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewHomeManager: %v", err)
	}
	for _, bad := range []string{"", "..", "../etc", "alice/bob", "a..b"} {
		if _, err := hm.PathFor(bad); err == nil {
			t.Fatalf("expected owner %q to be rejected", bad)
		}
	}
	dir, err := hm.EnsureHome("alice")
	if err != nil {
		t.Fatalf("EnsureHome: %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("expected home dir %s to exist: %v", dir, err)
	}
}

func TestWorkspaceLifecycleAndCleanupPreservesHome(t *testing.T) {
	ctx := context.Background()
	baseDir := filepath.Join(t.TempDir(), "homes")
	hm, err := NewHomeManager(baseDir)
	if err != nil {
		t.Fatalf("NewHomeManager: %v", err)
	}
	rt := newMockRuntime()
	st := newMemStore()
	cat := NewImageCatalog(nil, "base", false)

	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	mgr, err := NewManager(ManagerConfig{
		NodeName:    "node-1",
		HostAddress: "10.0.0.5",
		DefaultEnv:  map[string]string{"GLOBAL_VAR": "1", "SHARED": "global"},
		StaticUserEnv: map[string]map[string]string{
			"alice": {"SHARED": "user", "GIT_AUTHOR_NAME": "Alice"},
		},
	}, cat, hm, rt, st)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.now = func() time.Time { return now }

	if _, err := mgr.SetUserEnv("alice", map[string]string{"PIP_INDEX_URL": "https://pypi.internal/simple"}); err != nil {
		t.Fatalf("SetUserEnv: %v", err)
	}

	ws, err := mgr.Create(ctx, CreateRequest{
		Name:          "dev",
		Owner:         "alice",
		Image:         "pytorch",
		TTLSeconds:    60,
		EnableJupyter: true,
		EnableVSCode:  true,
		Env:           map[string]string{"WS_ONLY": "yes"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if ws.State != StateRunning {
		t.Fatalf("expected RUNNING, got %s", ws.State)
	}
	if ws.Env["SHARED"] != "user" || ws.Env["PIP_INDEX_URL"] != "https://pypi.internal/simple" || ws.Env["WS_ONLY"] != "yes" {
		t.Fatalf("unexpected merged env: %+v", ws.Env)
	}
	if !ws.Jupyter.Running || !strings.HasPrefix(ws.Jupyter.URL, "http://10.0.0.5:") {
		t.Fatalf("expected JupyterLab running, got %+v", ws.Jupyter)
	}
	if !ws.VSCode.Running || !strings.HasPrefix(ws.VSCode.URL, "http://10.0.0.5:") {
		t.Fatalf("expected VS Code running, got %+v", ws.VSCode)
	}

	// Write a marker file inside Alice's persistent home directory.
	marker := filepath.Join(ws.HomeDir, "notebook.ipynb")
	if err := os.WriteFile(marker, []byte("{}"), 0600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	// Stop & restart workspace.
	stopped, err := mgr.Stop(ctx, ws.ID, "alice")
	if err != nil || stopped.State != StateStopped || stopped.Jupyter.Running || stopped.VSCode.Running {
		t.Fatalf("unexpected stop state: %+v, err=%v", stopped, err)
	}
	restarted, err := mgr.Start(ctx, ws.ID, "alice")
	if err != nil || restarted.State != StateRunning || !restarted.Jupyter.Running || !restarted.VSCode.Running {
		t.Fatalf("unexpected restart state: %+v, err=%v", restarted, err)
	}

	// Advance clock past TTL and run cleanup reaper.
	now = now.Add(2 * time.Minute)
	cleaned, err := mgr.CleanupExpired(ctx)
	if err != nil || cleaned != 1 {
		t.Fatalf("expected 1 cleaned workspace, got %d, err=%v", cleaned, err)
	}
	if len(mgr.List("")) != 0 {
		t.Fatalf("expected 0 workspaces after cleanup")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected persistent home file %s to survive cleanup: %v", marker, err)
	}
}

func TestBuildRunArgsDeterministic(t *testing.T) {
	args := BuildRunArgs(RunSpec{
		Name:     "tasch-ws-dev-123",
		Image:    "ubuntu:24.04",
		WorkDir:  "/workspace",
		CPUs:     4,
		MemoryMB: 8192,
		GPUs:     1,
		Env:      map[string]string{"B": "2", "A": "1"},
		Mounts:   []MountSpec{{HostPath: "/data/alice", ContainerPath: "/workspace"}},
		Ports:    []PortMapping{{HostPort: 8888, ContainerPort: 8888}},
	}, "/tmp/env")
	if !slices.Contains(args, "--gpus") || !slices.Contains(args, "/tmp/env") || slices.Contains(args, "A=1") {
		t.Fatalf("unexpected docker run args: %v", args)
	}
}
