//go:build chaos

package chaos

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"google.golang.org/grpc"
)

// proxy sits between the worker and the master and records what each told the other. It is the
// only way to know which results the worker was told are recorded.
type proxy struct {
	pb.UnimplementedSchedulerServiceServer

	port      int
	master    pb.SchedulerServiceClient
	connected atomic.Bool

	mu         sync.Mutex
	acks       []ack
	dispatches map[attemptKey]int
	// onAck and onDispatch run before the worker sees the message, on the proxy's goroutine.
	onAck      func(ack)
	onDispatch func(attemptKey)
}

type attemptKey struct {
	job     string
	attempt int64
}

// ack is a result the master told the worker it has recorded.
type ack struct {
	attemptKey
	success bool
	at      time.Time
}

func newProxy(t *testing.T, c *cluster) *proxy {
	t.Helper()
	p := &proxy{
		master:     pb.NewSchedulerServiceClient(dialMaster(t, c.grpcPort)),
		dispatches: map[attemptKey]int{},
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.port = lis.Addr().(*net.TCPAddr).Port
	server := grpc.NewServer()
	pb.RegisterSchedulerServiceServer(server, p)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return p
}

// hooks replaces both hooks; nil removes one.
func (p *proxy) hooks(onAck func(ack), onDispatch func(attemptKey)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onAck, p.onDispatch = onAck, onDispatch
}

func (p *proxy) recordedAcks() []ack {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ack(nil), p.acks...)
}

// acked reports whether the worker was told that a result of this attempt is recorded.
func (p *proxy) acked(job string, attempt int64) bool {
	for _, a := range p.recordedAcks() {
		if a.job == job && a.attempt == attempt {
			return true
		}
	}
	return false
}

func (p *proxy) ReportResult(ctx context.Context, req *pb.ReportResultRequest) (*pb.ReportResultResponse, error) {
	resp, err := p.master.ReportResult(ctx, req)
	if err != nil || !resp.Acknowledged {
		return resp, err
	}
	a := ack{attemptKey{req.JobId, req.Attempt}, req.Success, time.Now()}
	p.mu.Lock()
	p.acks = append(p.acks, a)
	hook := p.onAck
	p.mu.Unlock()
	if hook != nil {
		hook(a)
	}
	return resp, nil
}

func (p *proxy) AcknowledgeStart(ctx context.Context, req *pb.AcknowledgeStartRequest) (*pb.AcknowledgeStartResponse, error) {
	return p.master.AcknowledgeStart(ctx, req)
}

func (p *proxy) ClusterStatus(ctx context.Context, req *pb.ClusterStatusRequest) (*pb.ClusterStatusResponse, error) {
	return p.master.ClusterStatus(ctx, req)
}

func (p *proxy) WatchDispatch(req *pb.WatchDispatchRequest, worker grpc.ServerStreamingServer[pb.DispatchMessage]) error {
	// The worker believes it is connected as soon as the proxy answers, and reconnects at once
	// when the stream ends. The pause keeps it from spinning while the master is away.
	fail := func(err error) error {
		p.connected.Store(false)
		select {
		case <-time.After(200 * time.Millisecond):
		case <-worker.Context().Done():
		}
		return err
	}
	stream, err := p.master.WatchDispatch(worker.Context(), req)
	if err != nil {
		return fail(err)
	}
	p.connected.Store(true)
	for {
		msg, err := stream.Recv()
		if err != nil {
			return fail(err)
		}
		key := attemptKey{msg.JobId, msg.Attempt}
		execute := msg.Action == "execute" || msg.Action == ""
		var hook func(attemptKey)
		if execute {
			if msg.EnvVars == nil {
				msg.EnvVars = map[string]string{}
			}
			msg.EnvVars["CHAOS_JOB"] = msg.JobId
			msg.EnvVars["CHAOS_ATTEMPT"] = fmt.Sprint(msg.Attempt)
			p.mu.Lock()
			p.dispatches[key]++
			hook = p.onDispatch
			p.mu.Unlock()
		}
		if hook != nil {
			hook(key)
		}
		if err := worker.Send(msg); err != nil {
			return err
		}
	}
}
