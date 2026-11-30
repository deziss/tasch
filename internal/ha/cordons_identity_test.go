package ha

import (
	"testing"
	"time"
)

// TestCordonsAreCaseInsensitiveOnNodeName is the mixed-OS cordon regression test.
//
// An operator types the node name; the scheduler checks the name the node advertised through
// gossip. On a Windows worker those differ in case, and before the names were canonicalised the
// cordon was recorded under one key and looked up under another: `tasch nodes cordon` reported
// success while the node kept receiving work.
func TestCordonsAreCaseInsensitiveOnNodeName(t *testing.T) {
	c := NewCordons()
	c.Set("DESKTOP-7F3K2LM", "maintenance", time.Now())

	for _, spelling := range []string{"DESKTOP-7F3K2LM", "desktop-7f3k2lm", " Desktop-7F3K2LM "} {
		if !c.IsCordoned(spelling) {
			t.Errorf("IsCordoned(%q) = false, want true: one node must have one identity", spelling)
		}
		if got := c.Reason(spelling); got != "maintenance" {
			t.Errorf("Reason(%q) = %q, want %q", spelling, got, "maintenance")
		}
	}

	if !c.Clear("desktop-7f3k2lm") {
		t.Fatal("Clear with the lower-case spelling did not lift the cordon")
	}
	if c.IsCordoned("DESKTOP-7F3K2LM") {
		t.Error("the cordon survived an uncordon issued under a different spelling")
	}
}

// TestCordonsRestoreMigratesStoredCase covers the upgrade path: a cordon persisted by an older
// master stored the raw hostname, and must still bind to the node after names were normalised
// rather than lingering as a cordon for a machine that no longer exists under that name.
func TestCordonsRestoreMigratesStoredCase(t *testing.T) {
	c := NewCordons()
	c.Restore(map[string]CordonEntry{"WIN-NODE-01": {Reason: "old", Since: time.Now()}})

	if !c.IsCordoned("win-node-01") {
		t.Fatal("a cordon restored under an upper-case name does not match the canonical name")
	}
	if snap := c.Snapshot(); len(snap) != 1 {
		t.Fatalf("snapshot has %d entries, want 1 keyed canonically", len(snap))
	} else if _, ok := snap["win-node-01"]; !ok {
		t.Errorf("snapshot keys = %v, want the canonical key", keys(snap))
	}
}

func keys(m map[string]CordonEntry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
