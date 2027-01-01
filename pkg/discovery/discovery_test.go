package discovery

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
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
	if hasAddress(a.Members(), seed) {
		t.Error("present before joining")
	}
	if err := a.Join([]string{seed}); err != nil {
		t.Fatal(err)
	}
	if !hasAddress(a.Members(), seed) {
		t.Error("not present after joining")
	}
}

// The library goes on changing the nodes it reports, so callers must get copies.
func TestMembersAreCopies(t *testing.T) {
	r := &roster{}
	e := &eventDelegate{roster: r}
	node := &memberlist.Node{Name: "a", Addr: net.IPv4(10, 0, 0, 1).To4(), Meta: []byte("1")}
	e.NotifyJoin(node)
	got := r.members()[0]
	node.Meta[0], node.Addr[3] = '2', 2
	if string(got.Meta) != "1" || got.Addr.String() != "10.0.0.1" {
		t.Errorf("a returned member changed to %s %s", got.Meta, got.Addr)
	}
	e.NotifyUpdate(node)
	if got := r.members()[0]; string(got.Meta) != "2" {
		t.Errorf("after an update the metadata is %s, want 2", got.Meta)
	}
	e.NotifyLeave(node)
	if n := len(r.members()); n != 0 {
		t.Errorf("%d members after the only one left", n)
	}
}

// Another worker can tell this one that the master is back before the master knows this one.
func TestASeedThatWasAwayIsContactedAgain(t *testing.T) {
	d := start(t, "worker", 0)
	node := &memberlist.Node{Name: "master", Addr: net.IPv4(127, 0, 0, 1), Port: 7946}
	e := &eventDelegate{roster: d.roster}
	seeds := []string{"127.0.0.1:7946"}
	e.NotifyJoin(node)
	if got := d.toContact(seeds); len(got) != 0 {
		t.Errorf("toContact = %v while the master was never away", got)
	}
	e.NotifyLeave(node)
	e.NotifyJoin(node)
	if got := d.toContact(seeds); len(got) != 1 {
		t.Errorf("toContact = %v after the master was away, want it", got)
	}
}
