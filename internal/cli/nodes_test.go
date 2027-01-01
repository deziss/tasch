package cli

import (
	"strings"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

func TestNodeStatus(t *testing.T) {
	seen := time.Date(2027, 1, 2, 3, 4, 5, 0, time.Local)
	for want, state := range map[string]*pb.NodeSchedulingState{
		"READY":                          {},
		"CORDONED":                       {Cordoned: true, CircuitBroken: true},
		"CIRCUIT-BROKEN":                 {CircuitBroken: true},
		"DOWN since 2027-01-02 03:04:05": {Down: true, Cordoned: true, LastSeen: seen.Unix()},
	} {
		if got := nodeStatus(state); got != want {
			t.Errorf("%v: %q, want %q", state, got, want)
		}
	}
	if got := nodeStatus(nil); !strings.Contains(got, "READY") {
		t.Errorf("from an old master: %q", got)
	}
}
