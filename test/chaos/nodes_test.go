//go:build chaos

package chaos

import (
	"context"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// TestDownNode checks that a worker that crashed stays listed as down, also after the master was
// killed, until it is forgotten, and that it is listed again when it returns.
func TestDownNode(t *testing.T) {
	t.Parallel()
	c := newCluster(t, 0)
	state := func() *pb.NodeSchedulingState {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := c.client.WorkerStatus(ctx, &pb.WorkerStatusRequest{})
		if err != nil {
			return nil
		}
		return resp.NodeState[workerName]
	}
	down := func() bool { return state().GetDown() }

	c.startMaster()
	c.startWorker()
	time.Sleep(time.Second) // for the master to save it
	c.worker.kill()
	killed := time.Now()
	c.eventually(30*time.Second, "the killed worker is down", down)
	time.Sleep(time.Second)
	seen := state().GetLastSeen()
	if late := seen - killed.Unix(); late < -10 || late > 15 {
		t.Errorf("last seen %d seconds after it was killed", late)
	}

	c.killMaster()
	c.startMaster()
	if st := state(); !st.GetDown() || st.GetLastSeen() != seen {
		t.Errorf("after the master restarted: %v, want down since %d", st, seen)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.client.ForgetNode(ctx, &pb.ForgetNodeRequest{NodeName: workerName}); err != nil {
		t.Fatal(err)
	}
	c.killMaster()
	c.startMaster()
	if st := state(); st != nil {
		t.Errorf("after it was forgotten: %v", st)
	}

	c.startWorker() // waits until it is up
	c.mustStillWork()
}
