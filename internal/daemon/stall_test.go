package daemon

import (
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/store"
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

func TestConcurrentCordonsAndReservationsAreAllSaved(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	m := newTestMaster(t)
	m.store = db
	start := time.Now().Add(time.Hour).Unix()
	const rounds, each = 20, 8
	for round := range rounds {
		var wg sync.WaitGroup
		for i := range each {
			name := fmt.Sprintf("n%d-%d", round, i)
			wg.Add(2)
			go func() {
				defer wg.Done()
				if _, err := m.CordonNode(adminCtx(), &pb.CordonNodeRequest{NodeName: name, Cordon: true}); err != nil {
					t.Error(err)
				}
			}()
			go func() {
				defer wg.Done()
				if _, err := m.CreateReservation(adminCtx(), &pb.CreateReservationRequest{
					Nodes: []string{name}, StartTime: start, EndTime: start + 3600}); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		cordons, _ := db.LoadCordons()
		reservations, _ := db.LoadReservations()
		if want := (round + 1) * each; len(cordons) != want || len(reservations) != want {
			t.Fatalf("round %d: %d cordons and %d reservations saved, want %d of each", round, len(cordons), len(reservations), want)
		}
	}
}

// Such a time cannot be written to the database, and would keep everything else from being saved.
func TestAnImpossibleStartTimeInAClaimIsIgnored(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	m := newTestMaster(t)
	w := store.NewWriter(db.SaveChanges)
	defer func() { _ = w.Close() }()
	m.persist, m.queue.OnJobChange = w, w.Job
	id := m.submit(t, adminCtx(), simpleJob())
	j := m.startJob(t, id, "node-a")
	m.adoptReportedJobs("node-a", []*pb.RunningJob{{JobId: id, Attempt: j.Attempt, StartTime: math.MaxInt64 / 4}})
	if got, _ := m.queue.GetJob(id); got.StartTime.After(time.Now()) {
		t.Errorf("start time %s", got.StartTime)
	}
	m.submit(t, adminCtx(), simpleJob())
}
