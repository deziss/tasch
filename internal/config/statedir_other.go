//go:build !windows

package config

import "runtime"

// platformStateDir is /var/lib/tasch, the FHS location Tasch's packaging creates on Linux.
//
// macOS deliberately has none: there is no /var/lib convention there, and a laptop node should keep
// its state in ~/.tasch like any other user tool. Returning "" is what makes stateDir fall through
// to the per-user directory, and keeps a developer's source tree free of stray databases.
func platformStateDir() string {
	if runtime.GOOS == "darwin" {
		return ""
	}
	return "/var/lib/tasch"
}
