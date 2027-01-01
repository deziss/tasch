package discovery

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func start(t *testing.T, name string, port int) *NodeDiscovery {
	t.Helper()
	d, err := NewNodeDiscovery(name, port, nil, "127.0.0.1", port, nil, &Options{Profile: "local"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Shutdown() })
	return d
}

func sees(d *NodeDiscovery, name string) bool {
	for _, m := range d.Members() {
		if m.Name == name {
			return true
		}
	}
	return false
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 20 s: %s", what)
		}
	}
}

// A worker that has given up on the master must find it again, whether it notices the master's
// return by itself or is told about it. The other worker makes sure that not being alone is not
// mistaken for being in touch with the master.
func TestAWorkerReturnsAfterTheMasterWasAway(t *testing.T) {
	for name, interval := range map[string]time.Duration{"by itself": 200 * time.Millisecond, "when told": time.Hour} {
		t.Run(name, func(t *testing.T) {
			master := start(t, "master", 0)
			port := int(master.list.LocalNode().Port)
			worker, other := start(t, "worker", 0), start(t, "other", 0)
			seeds := []string{fmt.Sprintf("127.0.0.1:%d", port)}
			for _, d := range []*NodeDiscovery{worker, other} {
				if err := d.Join(seeds); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			now := make(chan struct{}, 1)
			go worker.StayJoined(ctx, seeds, interval, now)

			_ = master.Shutdown() // without a goodbye, like a crash
			eventually(t, "the worker gives up on the master", func() bool { return !sees(worker, "master") })
			master = start(t, "master", port)
			if name == "when told" {
				now <- struct{}{}
			}
			eventually(t, "the master sees the worker", func() bool { return sees(master, "worker") })
		})
	}
}

func TestSeedIsPresent(t *testing.T) {
	a, b := start(t, "a", 0), start(t, "b", 0)
	seed := fmt.Sprintf("localhost:%d", b.list.LocalNode().Port)
	if a.present(seed) {
		t.Error("present before joining")
	}
	if err := a.Join([]string{seed}); err != nil {
		t.Fatal(err)
	}
	if !a.present(seed) {
		t.Error("not present after joining")
	}
}
