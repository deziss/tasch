//go:build !windows

package setup

// serviceInstallHint is the systemd next step. On these platforms a node started from a shell also
// dies with the shell, but the unit ships with the package and delegates the cgroup controllers, so
// the hint points at that file rather than at generating one - a generated unit would silently differ
// from the reviewed one whose `Delegate=` line is what keeps jobs confined.
const serviceInstallHint = "  Run the node as a service so it survives logout and starts at boot:\n" +
	"      sudo cp packaging/tasch.service /etc/systemd/system/\n" +
	"      sudo systemctl daemon-reload && sudo systemctl enable --now tasch\n" +
	"    A node started with `tasch start` stops when this shell exits."
