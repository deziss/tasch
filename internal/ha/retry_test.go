package ha

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
)

// TestStoresRetryAlike runs the same retry through both stores, so that the scheduling code can
// rely on one behaviour. It also covers the trip through the raft log.
func TestStoresRetryAlike(t *testing.T) {
	local := scheduler.NewGlobalScheduler()
	cluster := newTestCluster(t, 1)

	for name, tt := range map[string]struct {
		store Store
		queue *scheduler.GlobalScheduler
	}{
		"direct":     {NewDirect(local, scheduler.NewFairshareCalculator(), NewCordons(), NewReservations()), local},
		"replicated": {NewReplicated(cluster.nodes[0]), cluster.fsms[0].Queue()},
	} {
		t.Run(name, func(t *testing.T) {
			job := testJob("j1")
			job.MaxRetries = 2
			if err := tt.store.Enqueue(job); err != nil {
				t.Fatal(err)
			}
			_, attempt, ok := tt.store.Dispatch("j1", "node-a")
			if !ok {
				t.Fatal("dispatch failed")
			}
			at := time.Now().Add(time.Hour)
			if _, ok := tt.store.Retry("j1", attempt+1, at, "", ""); ok {
				t.Error("retried an attempt that is not running")
			}
			got, ok := tt.store.Retry("j1", attempt, at, "partial", "exit 1")
			if !ok || got == nil {
				t.Fatal("Retry refused the running attempt")
			}
			stored, _ := tt.queue.GetJob("j1")
			for _, j := range []*scheduler.Job{got, stored} {
				if j.State != scheduler.StateQueued || j.RetryCount != 1 || !j.NotBefore.Equal(at) ||
					j.Output != "partial" || j.Error != "exit 1" {
					t.Errorf("after the retry: %+v", j)
				}
			}
		})
	}
}

// TestSnapshotKeepsTheRetryTime covers a master that catches up from a snapshot: without the time
// it would start the retry at once.
func TestSnapshotKeepsTheRetryTime(t *testing.T) {
	original := newTestFSM()
	at := time.Now().Add(time.Hour)
	apply(t, original, &Command{Type: CmdEnqueue, Job: testJob("j1")})
	apply(t, original, &Command{Type: CmdDispatch, JobID: "j1", Node: "node-a"})
	apply(t, original, &Command{Type: CmdRetry, JobID: "j1", Attempt: 1, At: at, Error: "exit 1"})

	snapshot, err := original.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	sink := &memorySink{}
	if err := snapshot.Persist(sink); err != nil {
		t.Fatal(err)
	}
	restored := newTestFSM()
	if err := restored.Restore(io.NopCloser(bytes.NewReader(sink.Bytes()))); err != nil {
		t.Fatal(err)
	}
	job, ok := restored.Queue().GetJob("j1")
	if !ok || !job.NotBefore.Equal(at) || job.RetryCount != 1 {
		t.Fatalf("restored as %+v, want a retry at %v", job, at)
	}
	if head := restored.Queue().PeekRunnable(); head != nil {
		t.Error("the restored replica would start the retry early")
	}
}

// TestReplicasApplyTheLeadersQueueLimit covers masters whose limits differ, which also happens to
// one master that replays its log after the limit was lowered. Applying its own limit, a replica
// refused jobs the leader had confirmed, and they were gone once it became the leader.
func TestReplicasApplyTheLeadersQueueLimit(t *testing.T) {
	cluster := newTestCluster(t, 3)
	leader := cluster.waitForLeader(t, 15*time.Second)
	const limit = 4
	for i, node := range cluster.nodes {
		cluster.fsms[i].Queue().MaxQueueSize = 1
		if node == leader {
			cluster.fsms[i].Queue().MaxQueueSize = limit
		}
	}

	store := NewReplicated(leader)
	for _, id := range []string{"j1", "j2"} {
		if err := store.Enqueue(testJob(id)); err != nil {
			t.Fatalf("enqueue %s: %v", id, err)
		}
	}
	if err := store.EnqueueBatch([]*scheduler.Job{testJob("a1"), testJob("a2")}); err != nil {
		t.Fatalf("enqueue batch: %v", err)
	}
	// The leader's own limit still holds.
	if err := store.Enqueue(testJob("over")); err == nil {
		t.Error("the leader accepted a job over its limit")
	}
	if err := store.EnqueueBatch([]*scheduler.Job{testJob("over-1")}); err == nil {
		t.Error("the leader accepted an array over its limit")
	}

	for i, fsm := range cluster.fsms {
		deadline := time.Now().Add(5 * time.Second)
		for fsm.Queue().QueueLen() != limit && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if got := fsm.Queue().QueueLen(); got != limit {
			t.Errorf("node-%d holds %d jobs, want the %d the leader confirmed", i, got, limit)
		}
	}
}
