//go:build chaos

package chaos

import (
	"syscall"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// The first retry of a job starts 10 seconds after its failure. retryLimit leaves room for the
// one job per second the master starts, and for slow machines.
const retryLimit = 45 * time.Second

// TestRetriesSurviveKills kills the master while failed jobs wait for their retry, and again when
// the last attempt has failed.
func TestRetriesSurviveKills(t *testing.T) {
	t.Parallel()
	sharded(t, func(t *testing.T, shards int) {
		n := share(10, shards, 2)
		rng := newRand(t, 0)
		for round := 0; n.more(round); round++ {
			retryRound(t, between(rng, 0, 3*time.Second))
		}
	})
}

func retryRound(t *testing.T, pauseBeforeKill time.Duration) {
	c := newCluster(t, 1)
	c.wrapper = slowDisk(t, 1)
	l := newLedger(c)
	c.startMaster()
	c.startWorker()
	c.findWorkerAtStart()

	hopeless := c.submit(&pb.SubmitJobRequest{Command: c.record("hopeless") + "; exit 1"})
	flaky := c.submit(&pb.SubmitJobRequest{Command: c.record("flaky") + `; [ "$CHAOS_ATTEMPT" -ge 2 ]`})
	stopped := c.submit(&pb.SubmitJobRequest{Command: c.record("stopped") + "; exit 1"})
	after := func(id, mode, label string) string {
		return c.submit(&pb.SubmitJobRequest{Command: c.record(label),
			DependsOn: []string{id}, DependencyMode: mode})
	}
	never := after(hopeless, "afterok", "never")
	cleanup := after(hopeless, "afternotok", "cleanup")
	next := after(flaky, "afterok", "next")

	c.eventually(retryLimit, "the first attempts end", func() bool {
		return c.proxy.acked(hopeless, 1) && c.proxy.acked(flaky, 1) && c.proxy.acked(stopped, 1)
	})
	cancelWaiting(c, l, stopped)
	// Kill somewhere in the wait, which is 10 seconds long.
	time.Sleep(pauseBeforeKill)
	checkNotFailedEarly(c, l, flaky, next)
	c.killMaster()
	c.startMaster()

	// The same cancel without a kill before the retry is due.
	stoppedLater := c.submit(&pb.SubmitJobRequest{Command: c.record("stopped-later") + "; exit 1"})
	c.eventually(retryLimit, "one more first attempt ends", func() bool { return c.proxy.acked(stoppedLater, 1) })
	cancelWaiting(c, l, stoppedLater)

	// The second attempts run. Strike again the moment the master has recorded the last failure,
	// before its next scheduling round can look at the dependants.
	struck := make(chan struct{})
	c.proxy.hooks(func(a ack) {
		if a.job == hopeless && a.attempt == 2 {
			c.signalMaster(syscall.SIGKILL)
			close(struck)
		}
	}, nil)
	for deadline := time.Now().Add(retryLimit); ; time.Sleep(200 * time.Millisecond) {
		select {
		case <-struck:
		default:
			if time.Now().Before(deadline) {
				if c.runsOf("flaky") < 2 {
					checkNotFailedEarly(c, l, flaky, next)
				}
				continue
			}
		}
		break
	}
	c.proxy.hooks(nil, nil)
	c.killMaster()
	c.startMaster()

	c.within(retryLimit, func() bool { return c.runsOf("cleanup") > 0 && c.runsOf("next") > 0 && isFinal(c.state(never)) })
	time.Sleep(3 * time.Second) // for jobs that should not run to show themselves

	for label, want := range map[string]int{"hopeless": 2, "flaky": 2} {
		if got := c.runsOf(label); got != want {
			l.violate(ruleRetryLost, "the %s job ran %d times instead of %d", label, got, want)
		}
	}
	for label, id := range map[string]string{"stopped": stopped, "stopped-later": stoppedLater} {
		if got := c.runsOf(label); got > 1 {
			l.violate(ruleRetryRevived, "job %s (%s) ran %d times and is %s", id, label, got, c.state(id))
		}
	}
	if got := c.runsOf("never"); got > 0 {
		l.violate(ruleDependantRan, "afterok job %s ran; job %s before it is %s", never, hopeless, c.state(hopeless))
	}
	if state := c.state(never); state != "FAILED" {
		l.violate(ruleDependantHang, "afterok job %s is %s", never, state)
	}
	if got := c.runsOf("cleanup"); got != 1 {
		l.violate(ruleDependantLost, "afternotok job %s ran %d times and is %s", cleanup, got, c.state(cleanup))
	}
	if got := c.runsOf("next"); got != 1 {
		l.violate(ruleDependantLost, "afterok job %s ran %d times and is %s", next, got, c.state(next))
	}
	l.checkResults(map[attemptKey]bool{})
	l.checkAttempts()
	l.report()
	c.stopAll()
}

// cancelWaiting cancels a job that waits for its retry. That must stop the retry: whatever final
// state the answer names, the client was told that this job is over.
func cancelWaiting(c *cluster, l *ledger, id string) {
	state, ok := l.cancel(id)
	if !ok {
		c.t.Fatalf("a healthy master did not confirm the cancel of job %s", id)
	}
	l.confirmFinal(id, state)
}

// checkNotFailedEarly looks at a job that waits for one that will be retried. The first failure
// does not decide anything yet.
func checkNotFailedEarly(c *cluster, l *ledger, first, next string) {
	l.mu.Lock()
	known := len(l.violations[ruleDependantLost]) > 0
	l.mu.Unlock()
	if known {
		return
	}
	if state, ok := l.observe(next); ok && isFinal(state) {
		l.violate(ruleDependantLost, "job %s is %s while job %s still has an attempt left", next, state, first)
	}
}

// TestDependenciesSurviveKills restarts the master between the failure of a job and the moment
// the job that depends on it could start.
func TestDependenciesSurviveKills(t *testing.T) {
	t.Parallel()
	n := share(5, 1, 2)
	for round := 0; n.more(round); round++ {
		dependencyRound(t)
	}
}

func dependencyRound(t *testing.T) {
	c := newCluster(t, 0)
	c.wrapper = slowDisk(t, 1)
	l := newLedger(c)
	c.startMaster()
	c.startWorker()
	c.findWorkerAtStart()

	// A job with two dependencies: one fails at once, the other ends after the restart.
	slow := c.submit(&pb.SubmitJobRequest{Command: c.waitForGate("gate")})
	failing := c.submit(&pb.SubmitJobRequest{Command: "exit 1"})
	both := c.submit(&pb.SubmitJobRequest{Command: c.record("both"), DependsOn: []string{slow, failing}})
	c.eventually(30*time.Second, "one dependency runs and the other fails", func() bool {
		return c.proxy.acked(failing, 1) && c.state(slow) == "RUNNING"
	})
	time.Sleep(time.Second) // saved, also by a master that confirms too early
	c.killMaster()
	c.startMaster()
	c.openGate("gate")
	// The worker may have to wait before it can report.
	c.eventually(90*time.Second, "the slow dependency ends", func() bool { return isFinal(c.state(slow)) })

	// The master dies the moment it has recorded the failure.
	struck := make(chan struct{})
	gated := c.submit(&pb.SubmitJobRequest{Command: c.waitForGate("fail") + "; exit 1"})
	single := c.submit(&pb.SubmitJobRequest{Command: c.record("single"), DependsOn: []string{gated}})
	c.eventually(30*time.Second, "the next job runs", func() bool { return c.state(gated) == "RUNNING" })
	time.Sleep(time.Second)
	c.proxy.hooks(func(a ack) {
		if a.job == gated {
			c.signalMaster(syscall.SIGKILL)
			close(struck)
		}
	}, nil)
	c.openGate("fail")
	select {
	case <-struck:
	case <-time.After(30 * time.Second):
		t.Fatal("the result of a failed job was not recorded within 30 seconds")
	}
	c.proxy.hooks(nil, nil)
	c.killMaster()
	c.startMaster()

	c.within(20*time.Second, func() bool { return isFinal(c.state(both)) && isFinal(c.state(single)) })
	for label, id := range map[string]string{"both": both, "single": single} {
		if c.runsOf(label) > 0 {
			l.violate(ruleDependantRan, "afterok job %s (%s) ran", id, label)
		} else if state := c.state(id); state != "FAILED" {
			l.violate(ruleDependantHang, "afterok job %s (%s) is %s", id, label, state)
		}
	}
	l.checkResults(map[attemptKey]bool{})
	l.checkAttempts()
	l.report()
	c.stopAll()
}
