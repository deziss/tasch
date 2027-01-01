//go:build chaos

package chaos

import (
	"syscall"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// outage is long enough for a worker to declare the master dead, which the fast gossip profile
// of these tests does after about 5 seconds.
const outage = 10 * time.Second

// TestOutage checks that a worker comes back after the master was away for longer than gossip
// waits: after a restart, and after a freeze. A job that runs meanwhile must run only once, and
// its result must be recorded.
func TestOutage(t *testing.T) {
	t.Parallel()
	for name, away := range map[string]func(c *cluster){
		"Restart": func(c *cluster) {
			c.killMaster()
			time.Sleep(outage)
			c.startMaster()
		},
		"Freeze": func(c *cluster) {
			c.signalMaster(syscall.SIGSTOP)
			time.Sleep(outage)
			c.signalMaster(syscall.SIGCONT)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 0)
			l := newLedger(c)
			c.startMaster()
			c.startWorker()
			job := c.submit(&pb.SubmitJobRequest{Command: c.record("job") + "; " + c.waitForGate("gate")})
			c.eventually(30*time.Second, "the job starts", func() bool { return c.runsOf("job") == 1 })
			time.Sleep(time.Second)

			away(c)
			c.openGate("gate")
			c.within(60*time.Second, func() bool { return c.proxy.acked(job, 1) })
			if state := c.state(job); state != "COMPLETED" {
				l.violate(ruleResultLost, "job %s succeeded, but is %s", job, state)
			}
			c.mustStillWork()
			l.checkAttempts()
			l.report()
		})
	}
}
