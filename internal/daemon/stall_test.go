package daemon

import (
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
)

// A disk that hangs does not return errors. It must count as failing all the same.
func TestAHangingDiskStopsTheMasterFromTakingWork(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)))
	connectWorkers(t, m, "node-a")
	for range 2 {
		if _, err := m.SubmitDistributedJob(adminCtx(), &pb.SubmitDistributedJobRequest{CelRequirement: "true", Command: "x", NumNodes: 1}); err != nil {
			t.Fatal(err)
		}
	}
	m.disk.stall()
	start := time.Now()
	schedulingTick(m.schedulerServer)
	if took := time.Since(start); took > saveTimeout+3*time.Second {
		t.Errorf("one scheduling cycle took %s; it must end after the first save that fails", took)
	}
	if ok, _ := m.readiness(); ok {
		t.Error("ready although nothing can be saved")
	}
	n := m.queue.QueueLen()
	_, err := m.SubmitJob(adminCtx(), simpleJob())
	wantUnavailable(t, "submit", err)
	if m.queue.QueueLen() != n {
		t.Error("the refused job was queued")
	}
	m.disk.heal()
	waitUntil(t, func() bool { ok, _ := m.readiness(); return ok })
}
