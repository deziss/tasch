package discovery

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/hashicorp/memberlist"
)

// StayJoined keeps this node in the cluster until ctx ends. Every interval it contacts the seeds
// that are not among the live members or have been away, and on a signal from now all of them.
//
// Memberlist stops contacting a node soon after declaring it dead. A worker joined only when it
// started, so after the master had been away for a minute neither would ever find the other again.
//
// The signal is for when the master is known to have restarted: it then knows no workers, while
// they may not have noticed that it was gone.
func (d *NodeDiscovery) StayJoined(ctx context.Context, seeds []string, interval time.Duration, now <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var failed []string
	for {
		var contact []string
		select {
		case <-ctx.Done():
			return
		case <-now:
			contact = seeds
		case <-ticker.C:
			contact = d.toContact(seeds)
			for _, seed := range failed {
				if !slices.Contains(contact, seed) {
					contact = append(contact, seed)
				}
			}
		}
		failed = nil
		before := d.list.NumMembers()
		for _, seed := range contact {
			if _, err := d.list.Join([]string{seed}); err != nil {
				failed = append(failed, seed)
				slog.Warn("cannot reach the cluster's gossip port, trying again", "seed", seed, "interval", interval, "error", err)
			}
		}
		if after := d.list.NumMembers(); len(contact) > len(failed) && after > before {
			slog.Info("rejoined the cluster", "members", after)
		}
	}
}

// toContact returns the seeds that are not among the live members, and those that have been away since
// the last call. One that is back may have been reported by another node, and then need not know this
// one yet.
func (d *NodeDiscovery) toContact(seeds []string) []string {
	away, live := d.roster.takeAway(), d.Members()
	var contact []string
	for _, seed := range seeds {
		if hasAddress(away, seed) || !hasAddress(live, seed) {
			contact = append(contact, seed)
		}
	}
	return contact
}

// hasAddress reports whether one of the nodes has the seed's address. It can miss one that advertises a
// different address than the seed's, in which case contacting it again is merely superfluous.
func hasAddress(nodes []*memberlist.Node, seed string) bool {
	host, port, err := net.SplitHostPort(seed)
	if err != nil {
		return false
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return false
	}
	for _, m := range nodes {
		if strconv.Itoa(int(m.Port)) != port {
			continue
		}
		for _, ip := range ips {
			if m.Addr.Equal(ip) {
				return true
			}
		}
	}
	return false
}
