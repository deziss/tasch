//go:build chaos

package chaos

import (
	"math/rand/v2"
	"syscall"
	"testing"
	"time"
)

// epoch is how many cycles one database lives through. Every job ever submitted stays in it, and
// a master that loads a hundred thousand of them tests something else.
const epoch = 25

// TestKillDuringSubmits kills the master again and again while clients submit and cancel as fast
// as they can. Whatever they were told must be true after each restart.
func TestKillDuringSubmits(t *testing.T) {
	t.Parallel()
	sharded(t, func(t *testing.T, shards int) {
		killLoop(t, share(50, shards, 1), func(c *cluster, l *ledger, rng *rand.Rand) {
			stop := l.load(rng, 4)
			time.Sleep(between(rng, 200*time.Millisecond, 1200*time.Millisecond))
			c.killMaster()
			stop()
		})
	})
}

// TestFreezeDuringSubmits stops the master in the middle of its work, as a suspended VM or a
// stalled host does, and either lets it go on or kills it while it is stopped.
func TestFreezeDuringSubmits(t *testing.T) {
	t.Parallel()
	killLoop(t, share(10, 1, 1), func(c *cluster, l *ledger, rng *rand.Rand) {
		stop := l.load(rng, 4)
		defer stop()
		time.Sleep(between(rng, 200*time.Millisecond, 600*time.Millisecond))
		c.signalMaster(syscall.SIGSTOP)
		// Short enough that the worker does not give the master up. TestOutage is about that.
		time.Sleep(between(rng, 200*time.Millisecond, 2500*time.Millisecond))
		if rng.IntN(3) > 0 {
			c.signalMaster(syscall.SIGCONT)
			time.Sleep(between(rng, 200*time.Millisecond, time.Second))
		}
		c.killMaster()
	})
}

// killLoop runs cycles that each end with a killed master, and checks the promises after each.
func killLoop(t *testing.T, n rounds, cycle func(*cluster, *ledger, *rand.Rand)) {
	rng := newRand(t, 0)
	done, damaged := 0, 0
	for n.more(done) {
		c := newCluster(t, 0)
		c.wrapper = slowDisk(t, 1)
		l := newLedger(c)
		c.startMaster()
		c.startWorker()
		c.findWorkerAtStart()
		for range epoch {
			from := l.mark()
			cycle(c, l, rng)
			l.checkSaved()
			c.startMaster()
			if l.check(from) > 0 {
				damaged++
			}
			if done++; !n.more(done) {
				break
			}
		}
		l.check(0)
		l.checkResults(map[attemptKey]bool{})
		l.checkAttempts()
		c.mustStillWork()
		l.report()
		c.stopAll()
	}
	t.Logf("confirmed submissions were lost in %d of %d cycles", damaged, done)
}
