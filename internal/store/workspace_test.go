package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/workspace"
)

func TestStoreWorkspacesAndUserEnv(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tasch.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	ws := &workspace.Workspace{
		ID:          "ws-12345678",
		Name:        "ml-dev",
		Owner:       "alice",
		Image:       "pytorch",
		DockerImage: "nvcr.io/nvidia/pytorch:24.09-py3",
		State:       workspace.StateRunning,
		HomeDir:     "/var/lib/tasch/homes/alice",
		WorkDir:     "/workspace",
		CreatedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}
	if err := s.SaveWorkspace(ws); err != nil {
		t.Fatalf("SaveWorkspace: %v", err)
	}
	loaded, err := s.LoadWorkspaces()
	if err != nil || len(loaded) != 1 || loaded[0].ID != ws.ID {
		t.Fatalf("LoadWorkspaces: got %+v, err=%v", loaded, err)
	}

	if err := s.SaveUserEnv("alice", map[string]string{"HF_HOME": "/workspace/.cache/hf"}); err != nil {
		t.Fatalf("SaveUserEnv: %v", err)
	}
	envs, err := s.LoadUserEnv()
	if err != nil || envs["alice"]["HF_HOME"] != "/workspace/.cache/hf" {
		t.Fatalf("LoadUserEnv: got %+v, err=%v", envs, err)
	}

	if err := s.DeleteWorkspace(ws.ID); err != nil {
		t.Fatalf("DeleteWorkspace: %v", err)
	}
	loaded, err = s.LoadWorkspaces()
	if err != nil || len(loaded) != 0 {
		t.Fatalf("expected 0 workspaces after delete, got %d, err=%v", len(loaded), err)
	}
}
