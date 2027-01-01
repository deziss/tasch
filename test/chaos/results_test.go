//go:build chaos

package chaos

import (
	"fmt"
	"math/rand/v2"
	"syscall"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// TestKillDuringResults kills the master at the worst moments in the life of a running job: right
// after it told the worker that a result is recorded, right after it sent a job out, and at
// random. Each execution is counted by job and attempt.
//
// The worker survives all of it, as it does when only the master's machine restarts.
func TestKillDuringResults(t *testing.T) {
	t.Parallel()
	sharded(t, func(t *testing.T, shards int) {
		n := share(25, shards, 1)
		rng := newRand(t, 0)
		c := newCluster(t, 0)
		c.wrapper = slowDisk(t, 10) // like a hard disk: the moments of interest are short
		l := newLedger(c)
		c.startMaster()
		c.startWorker()
		c.findWorkerAtStart()

		reported := map[attemptKey]bool{}
		for cycle := 0; n.more(cycle); cycle++ {
			resultsCycle(c, l, rng, reported)
		}

		// A worker that could not report waits longer each time, up to a minute.
		c.within(90*time.Second, func() bool { return len(unreported(c)) == 0 })
		for _, e := range unreported(c) {
			l.violate(ruleResultLost, "job %s attempt %s ran, but the master never took its result", e.job, e.attempt)
		}
		l.checkResults(reported)
		l.checkAttempts()
		c.mustStillWork()
		l.report()
	})
}

func resultsCycle(c *cluster, l *ledger, rng *rand.Rand, reported map[attemptKey]bool) {
	// One job starts per second, so a few are enough. Some fail, which is a result like any other.
	var jobs []string
	for range 3 {
		command := fmt.Sprintf("%s; sleep %.2f; exit %d", c.record("job"), rng.Float64(), rng.IntN(5)/4)
		jobs = append(jobs, c.submit(&pb.SubmitJobRequest{Command: command}))
	}

	// The hooks run inside the proxy, between the master's message and the worker.
	struck := make(chan struct{}, 1)
	strike := func() {
		c.signalMaster(syscall.SIGKILL)
		select {
		case struck <- struct{}{}:
		default:
		}
	}
	skip := rng.IntN(2) // the first or the second such moment
	moment := func() {
		if skip--; skip < 0 {
			strike()
		}
	}
	life := 15 * time.Second
	switch rng.IntN(3) {
	case 0:
		c.proxy.hooks(func(ack) { moment() }, nil)
	case 1:
		c.proxy.hooks(nil, func(attemptKey) { moment() })
	case 2:
		life = between(rng, 500*time.Millisecond, 4*time.Second)
	}

	// Meanwhile a client watches the jobs. Once it has seen one end, that must not change.
	ended := map[string]string{}
	timeout := time.After(life)
watch:
	for {
		for _, id := range jobs {
			if state, ok := l.observe(id); ok && isFinal(state) {
				ended[id] = state
			}
		}
		select {
		case <-struck:
			break watch
		case <-timeout:
			break watch
		case <-time.After(20 * time.Millisecond):
		}
	}
	c.proxy.hooks(nil, nil)
	c.killMaster()
	c.startMaster()

	for id, before := range ended {
		if after := c.state(id); after != before {
			l.violate(ruleTerminal, "job %s: a client saw %s, after the restart it is %s", id, before, after)
		}
	}
	l.checkResults(reported)
}

// unreported lists executions whose result no master has acknowledged.
func unreported(c *cluster) []execution {
	acked := map[string]bool{}
	for _, a := range c.proxy.recordedAcks() {
		acked[fmt.Sprintf("%s %d", a.job, a.attempt)] = true
	}
	var open []execution
	for _, e := range c.executions() {
		if !acked[e.job+" "+e.attempt] {
			open = append(open, e)
		}
	}
	return open
}
