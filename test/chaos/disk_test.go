//go:build chaos

package chaos

import (
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// TestDiskFull fills the disk the master saves to, and TestFileSizeLimit forbids its database to
// grow. Saves that still fit may be confirmed; the others must not.
func TestDiskFull(t *testing.T) {
	t.Parallel()
	diskTrouble(t, func(c *cluster) storageFault { return newFullDisk(t, c) })
}

func TestFileSizeLimit(t *testing.T) {
	t.Parallel()
	diskTrouble(t, func(*cluster) storageFault { return sizeLimit{} })
}

func diskTrouble(t *testing.T, newFault func(*cluster) storageFault) {
	c := newCluster(t, 0)
	fault := newFault(c)
	c.wrapper = fault.wrapper()
	l := newLedger(c)
	rng := newRand(t, 0)
	c.startMaster()

	// First the disk recovers while the master runs.
	stop := l.load(rng, 4)
	time.Sleep(500 * time.Millisecond)
	must(t, fault.begin(c))
	c.eventually(30*time.Second, "saves begin to fail", func() bool { return fault.fired(c) || l.errors() > 0 })
	checkNotReady(c, l)
	must(t, fault.end(c))
	stop()
	checkRecovers(c, l)
	c.killMaster()
	l.checkSaved()
	c.startMaster()
	t.Logf("recovered while running: %d submissions lost", l.check(0))

	// Then the master dies while it cannot save.
	from := l.mark()
	stop = l.load(rng, 4)
	time.Sleep(200 * time.Millisecond)
	must(t, fault.begin(c))
	time.Sleep(3 * time.Second)
	c.killMaster()
	stop()
	must(t, fault.end(c))
	l.checkSaved()
	c.startMaster()
	t.Logf("killed while it could not save: %d submissions lost", l.check(from))
	l.check(0)
	l.report()
}

// TestSyncFails makes every fsync of the database fail. The data may or may not reach the disk
// then, so nothing at all may be confirmed: no submission, no cancel and no result.
func TestSyncFails(t *testing.T) {
	t.Parallel()
	for _, recover := range []bool{true, false} {
		name := "KilledMeanwhile"
		if recover {
			name = "Recovers"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			syncFails(t, recover)
		})
	}
}

func syncFails(t *testing.T, recover bool) {
	c := newCluster(t, 0)
	fault := newSyncFault(t, c)
	c.wrapper = fault.wrapper()
	l := newLedger(c)
	rng := newRand(t, 0)
	c.startMaster()
	c.startWorker()

	running := c.submit(&pb.SubmitJobRequest{Command: c.waitForGate("gate"), Priority: 1})
	waiting := c.submit(&pb.SubmitJobRequest{Command: "true", DependsOn: []string{running}})
	c.eventually(30*time.Second, "the first job starts", func() bool { return c.state(running) == "RUNNING" })
	time.Sleep(time.Second) // all of this is saved by now

	must(t, fault.begin(c))
	began := time.Now()
	c.openGate("gate") // the job ends and the worker reports it
	stop := l.load(rng, 4)
	for range 2 {
		if state, ok := l.cancel(waiting); ok {
			l.violate(ruleFalseConfirm, "cancel of job %s was answered with %s", waiting, state)
		}
	}
	checkNotReady(c, l)
	time.Sleep(time.Second)
	if !recover {
		c.killMaster()
	}
	stop()
	// Everything up to here happened while no save could succeed.
	for _, sub := range l.subs {
		if sub.startedAt.After(began) {
			l.violate(ruleFalseConfirm, "submission of %s %s", sub.kind, sub.ids[0])
		}
	}
	for id, state := range l.finals {
		l.violate(ruleFalseConfirm, "cancel of job %s was answered with %s", id, state)
	}
	for _, a := range c.proxy.recordedAcks() {
		l.violate(ruleFalseConfirm, "result of job %s attempt %d", a.job, a.attempt)
	}
	if !fault.fired(c) {
		t.Fatal("harness: the master did not sync its database, so nothing was tested")
	}
	must(t, fault.end(c))

	if recover {
		checkRecovers(c, l)
		c.killMaster()
	}
	l.checkSaved()
	c.startMaster()
	t.Logf("%d submissions lost", l.check(0))

	// The worker keeps the result until the master has recorded it.
	if !c.within(60*time.Second, func() bool { return c.state(running) == "COMPLETED" }) {
		l.violate(ruleResultLost, "job %s finished, but is %s", running, c.state(running))
	}
	l.checkResults(map[attemptKey]bool{})
	l.checkAttempts()
	l.report()
}

// checkNotReady waits for the master to say that it cannot work.
func checkNotReady(c *cluster, l *ledger) {
	if !c.within(10*time.Second, func() bool { return !c.ready() }) {
		l.violate(ruleReadiness, "/ready still answers 200 after 10 seconds")
	}
	if c.master.exited() {
		l.violate(ruleExit, "see %s", c.masterLog.path)
		c.report(l)
	}
}

// checkRecovers expects new submissions to work soon after saves do, without a restart.
func checkRecovers(c *cluster, l *ledger) {
	rng := newRand(c.t, 1)
	if !c.within(30*time.Second, func() bool { return l.submitRandom(rng) && c.ready() }) {
		l.violate(ruleNoRecovery, "no submission succeeds, or /ready is not 200, after 30 seconds")
	}
}

// report ends the test early with what is known.
func (c *cluster) report(l *ledger) {
	l.report()
	c.t.FailNow()
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("harness: %v", err)
	}
}
