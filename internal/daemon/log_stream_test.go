package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"google.golang.org/grpc/codes"
)

// stalledStream is a viewer that stops reading: its first Send blocks until released.
type stalledStream struct {
	pb.SchedulerService_StreamLogsServer
	ctx     context.Context
	sending chan struct{}
	release chan struct{}
	sent    atomic.Int64
}

func (s *stalledStream) Context() context.Context { return s.ctx }

func (s *stalledStream) Send(*pb.LogMessage) error {
	if s.sent.Add(1) == 1 {
		close(s.sending)
		<-s.release
	}
	return nil
}

func streamToStalledViewer(t *testing.T, m *testMaster) (*stalledStream, string, chan error) {
	t.Helper()
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "true"})
	ctx, cancel := context.WithCancel(adminCtx())
	t.Cleanup(cancel)
	s := &stalledStream{ctx: ctx, sending: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- m.StreamLogs(&pb.LogStreamRequest{JobId: id}, s) }()
	<-s.sending
	return s, id, done
}

// The backlog was sent while holding the lock every log line needs, and the scheduler writes log
// lines: one viewer on a stalled connection stopped the whole cluster.
func TestAStalledLogViewerDoesNotBlockLogging(t *testing.T) {
	m := newTestMaster(t)
	stream, id, _ := streamToStalledViewer(t, m)
	defer close(stream.release)

	logged := make(chan struct{})
	go func() { m.appendLog(id, "INFO", "from the scheduler"); close(logged) }()
	select {
	case <-logged:
	case <-time.After(2 * time.Second):
		t.Fatal("writing a log line waits for a viewer that is not reading")
	}
}

// Lines written between sending the backlog and subscribing reached nobody.
func TestLogLinesDuringTheBacklogAreDelivered(t *testing.T) {
	m := newTestMaster(t)
	stream, id, _ := streamToStalledViewer(t, m)
	before := stream.sent.Load()
	go m.appendLog(id, "INFO", "during the backlog")
	time.Sleep(50 * time.Millisecond)
	close(stream.release)

	deadline := time.Now().Add(2 * time.Second)
	for stream.sent.Load() != before+1 {
		if time.Now().After(deadline) {
			t.Fatalf("viewer received %d lines, want %d", stream.sent.Load(), before+1)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStreamLogsEndsWhenTheMasterStops(t *testing.T) {
	m := newTestMaster(t)
	ctx, stop := context.WithCancel(context.Background())
	m.ctx = ctx
	stream, _, done := streamToStalledViewer(t, m)
	close(stream.release)
	stop()
	select {
	case err := <-done:
		wantCode(t, err, codes.Unavailable)
	case <-time.After(2 * time.Second):
		t.Fatal("the stream outlived the master")
	}
}

// "Draining" refused new submissions but kept starting queued jobs, which were then killed when
// the drain timed out.
func TestDrainingStopsDispatch(t *testing.T) {
	m := newTestMaster(t).withNodes(member("node-a", nodeAd(8, 16000, 0)))
	connectWorkers(t, m, "node-a")
	id := m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "true"})

	m.draining.Store(true)
	schedulingTick(m.schedulerServer)
	if n := len(m.queue.RunningJobs()); n != 0 {
		t.Fatalf("%d jobs were started while draining", n)
	}
	m.draining.Store(false)
	schedulingTick(m.schedulerServer)
	if n := len(m.queue.RunningJobs()); n != 1 {
		t.Fatalf("job %s did not start after the drain was lifted", id)
	}
}
