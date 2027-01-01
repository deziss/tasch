package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/export"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
)

func runMasters(t *testing.T, cfg *config.Config, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := MastersCmd(func() *config.Config { return cfg })
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

func stoppedMaster(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TASCH_DATA_DIR", dir)
	db, err := store.Open(filepath.Join(dir, "tasch.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveJob(&scheduler.Job{ID: "j1"}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestMastersExport(t *testing.T) {
	if err := stoppedMaster(t).Close(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "state")
	stdout, stderr, err := runMasters(t, config.DefaultConfig(), "export", "--output", out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{out, "single master", "job ", "1"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output %q does not mention %q", stdout, want)
		}
	}
	if !strings.Contains(stderr, "secret") {
		t.Errorf("stderr %q does not warn about secrets", stderr)
	}
	if _, err := export.ReadFile(out, nil); err != nil {
		t.Error(err)
	}
}

func TestMastersExportWhileTheMasterRuns(t *testing.T) {
	db := stoppedMaster(t)
	defer func() { _ = db.Close() }()
	_, _, err := runMasters(t, config.DefaultConfig(), "export", "--output", filepath.Join(t.TempDir(), "state"))
	if err == nil || !strings.Contains(err.Error(), "tasch stop") {
		t.Fatalf("err = %v, want it to say how to stop the master", err)
	}
}

// With HA on, tasch.db alone is not the state, so a missing log must not fall back to it.
func TestMastersExportOfAClusterNeedsTheRaftData(t *testing.T) {
	if err := stoppedMaster(t).Close(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.HA.Enabled, cfg.HA.DataDir = true, t.TempDir()
	_, _, err := runMasters(t, cfg, "export", "--output", filepath.Join(t.TempDir(), "state"))
	if err == nil || !strings.Contains(err.Error(), "raft.db") {
		t.Fatalf("err = %v, want it to name raft.db", err)
	}
}

func TestMastersExportNeedsAnOutput(t *testing.T) {
	if _, _, err := runMasters(t, config.DefaultConfig(), "export"); err == nil || !strings.Contains(err.Error(), "output") {
		t.Fatalf("err = %v, want it to ask for --output", err)
	}
}

func TestPrintExportShowsRefusedCommands(t *testing.T) {
	var out, errOut bytes.Buffer
	res := &export.Result{Refused: 3}
	res.Header.Source.Kind = export.SourceRaft
	printExport(&out, &errOut, export.Options{Cluster: &export.Cluster{}}, res)
	if !strings.Contains(out.String(), "3 command(s)") {
		t.Errorf("output %q does not show the refused commands", out.String())
	}
}
