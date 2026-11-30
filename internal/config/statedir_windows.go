//go:build windows

package config

import (
	"os"
	"path/filepath"
)

// platformStateDir is %ProgramData%\tasch, the Windows equivalent of /var/lib/tasch.
//
// ProgramData is the only machine-wide location a service running as LocalSystem, a service running
// as a managed service account, and an administrator running the CLI interactively can all read and
// write without one of them landing in a private profile. It also survives a user profile being
// deleted, which is what makes the node's job history recoverable after an operator rotates the
// service account.
func platformStateDir() string {
	base := os.Getenv("ProgramData")
	if base == "" {
		// ProgramData is missing only on a badly broken install; the default is where it would be.
		base = filepath.Join(`C:\`, "ProgramData")
	}
	return filepath.Join(base, "tasch")
}
