package discovery

import (
	"context"
	"log/slog"
	"net"
	"strconv"
	"time"
)

// StayJoined keeps this node in the cluster until ctx ends. Every interval it contacts the seeds
// that are not among the live members, and on a signal from now it contacts all of them.
//
// Memberlist stops contacting a node soon after declaring it dead. A worker joined only when it
// started, so after the master had been away for a minute neither would ever find the other again.
//
// The signal is for when the master is known to have restarted: it then knows no workers, while
// they may not have noticed that it was gone.
func (d *NodeDiscovery) StayJoined(ctx context.Context, seeds []string, interval time.Duration, now <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		var missing []string
		select {
		case <-ctx.Done():
			return
		case <-now:
			missing = seeds
		case <-ticker.C:
			for _, seed := range seeds {
				if !d.present(seed) {
					missing = append(missing, seed)
				}
			}
		}
		if len(missing) == 0 {
			continue
		}
		before := d.list.NumMembers()
		if _, err := d.list.Join(missing); err != nil {
			slog.Warn("cannot reach the cluster's gossip port, trying again", "seeds", missing, "interval", interval, "error", err)
		} else if after := d.list.NumMembers(); after > before {
			slog.Info("rejoined the cluster", "members", after)
		}
	}
}

// present reports whether a live member has the seed's address. It can miss one that advertises a
// different address than the seed's, in which case contacting it again is merely superfluous.
func (d *NodeDiscovery) present(seed string) bool {
	host, port, err := net.SplitHostPort(seed)
	if err != nil {
		return false
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return false
	}
	for _, m := range d.list.Members() {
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
