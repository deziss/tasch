package daemon

import "testing"

// TestLooksLikeTaschImage covers the name rule behind `tasch stop`'s safety check. A fixed name
// used to reject every renamed build (build.ps1 emits tasch-windows-amd64.exe), which left a
// healthy node unstoppable; the rule must still reject unrelated processes that reused the PID.
func TestLooksLikeTaschImage(t *testing.T) {
	own := []string{
		"tasch",
		"tasch.exe",
		"tasch-windows-amd64.exe",
		"tasch-linux-arm64",
		"tasch_darwin_arm64",
		"TASCH.EXE",
		`C:\anshu\learn\tasch\dist\bin\tasch-windows-amd64.exe`,
		"/usr/local/bin/tasch",
		"/opt/tasch/tasch",
	}
	for _, name := range own {
		if !looksLikeTaschImage(name) {
			t.Errorf("looksLikeTaschImage(%q) = false, want true", name)
		}
	}

	other := []string{
		"taschmonster.exe", // no separator after "tasch"
		"taschtasks",
		"bash",
		"node.exe",
		"mytasch",
		"",
	}
	for _, name := range other {
		if looksLikeTaschImage(name) {
			t.Errorf("looksLikeTaschImage(%q) = true, want false", name)
		}
	}
}
