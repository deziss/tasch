package daemon

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/api/v1/v1connect"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/ha"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
)

// serveGRPC runs srv on a loopback port with the master's real server options.
func serveGRPC(t *testing.T, srv pb.SchedulerServiceServer, opts ...grpc.DialOption) pb.SchedulerServiceClient {
	t.Helper()
	client, _ := serveGRPCWithServer(t, srv, opts...)
	return client
}

func serveGRPCWithServer(t *testing.T, srv pb.SchedulerServiceServer, opts ...grpc.DialOption) (pb.SchedulerServiceClient, *grpc.Server) {
	t.Helper()
	authn, err := auth.New(config.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := newGRPCServer(authn)
	pb.RegisterSchedulerServiceServer(s, srv)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)

	opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	conn, err := grpc.NewClient(lis.Addr().String(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewSchedulerServiceClient(conn), s
}

type panickingServer struct {
	pb.UnimplementedSchedulerServiceServer
}

func (panickingServer) SubmitJob(context.Context, *pb.SubmitJobRequest) (*pb.SubmitJobResponse, error) {
	panic("secret detail")
}

func (panickingServer) StreamLogs(*pb.LogStreamRequest, pb.SchedulerService_StreamLogsServer) error {
	panic("secret detail")
}

// One request that trips a bug must fail alone: gRPC does not recover handler panics, so it
// used to end the master and every other request with it.
func TestGRPCServerSurvivesPanickingHandlers(t *testing.T) {
	client := serveGRPC(t, panickingServer{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := client.SubmitJob(ctx, &pb.SubmitJobRequest{})
	wantInternalWithoutDetail(t, err)

	stream, err := client.StreamLogs(ctx, &pb.LogStreamRequest{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	wantInternalWithoutDetail(t, err)
}

func wantInternalWithoutDetail(t *testing.T, err error) {
	t.Helper()
	wantCode(t, err, codes.Internal)
	if got := err.Error(); strings.Contains(got, "secret detail") {
		t.Errorf("the panic value was sent to the client: %q", got)
	}
}

type panickingStore struct{ ha.Store }

func (panickingStore) IsLeader() bool { panic("secret detail") }

func TestHTTPAPIReportsPanicsAsInternal(t *testing.T) {
	m := newTestMaster(t, func(cfg *config.Config) { cfg.API.Enabled = true })
	authn, err := auth.New(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Not a nil dereference: that is a hardware fault first, and tracing one can crash the Go runtime
	// on Windows under the race detector.
	m.state = panickingStore{m.state}
	base := "http://" + startHTTPAPIOnFreePort(t, m.schedulerServer, m.cfg, authn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = httpClientWithToken(base, "").ClusterStatus(ctx, connect.NewRequest(&pb.ClusterStatusRequest{}))
	if code := connect.CodeOf(err); code != connect.CodeInternal {
		t.Fatalf("code = %s (%v), want internal", code, err)
	}
}

// blockingStream holds its log stream open until the connection goes away.
type blockingStream struct {
	pb.UnimplementedSchedulerServiceServer
	opened chan struct{}
}

func (b blockingStream) StreamLogs(_ *pb.LogStreamRequest, stream pb.SchedulerService_StreamLogsServer) error {
	b.opened <- struct{}{}
	<-stream.Context().Done()
	return stream.Context().Err()
}

// A graceful stop waits for every open stream, so one "logs --follow" kept the master from
// ever shutting down.
func TestStopGRPCDoesNotWaitForeverForAStream(t *testing.T) {
	srv := blockingStream{opened: make(chan struct{}, 1)}
	client, server := serveGRPCWithServer(t, srv)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := client.StreamLogs(ctx, &pb.LogStreamRequest{}); err != nil {
		t.Fatal(err)
	}
	<-srv.opened

	done := make(chan struct{})
	go func() { stopGRPC(server, 100*time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the server is still waiting for an open stream")
	}
}

// Workers ping every 30 seconds. gRPC's default server policy allows one ping per five minutes
// and closes the connection on the fourth ping. Slow because gRPC clients will not
// ping more often than every 10 seconds.
func TestGRPCServerAcceptsWorkerKeepalives(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 45 seconds")
	}
	t.Parallel()
	srv := blockingStream{opened: make(chan struct{}, 1)}
	client := serveGRPC(t, srv, grpc.WithKeepaliveParams(keepalive.ClientParameters{
		Time: 10 * time.Second, Timeout: 5 * time.Second, PermitWithoutStream: true}))
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	stream, err := client.StreamLogs(ctx, &pb.LogStreamRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Recv(); ctx.Err() == nil {
		t.Fatalf("an idle stream was closed: %v", err)
	}
}

func TestHTTPAPILimitsRequestBodies(t *testing.T) {
	m := newTestMaster(t, func(cfg *config.Config) { cfg.API.Enabled = true })
	authn, err := auth.New(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + startHTTPAPIOnFreePort(t, m.schedulerServer, m.cfg, authn)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := &pb.SubmitJobRequest{CelRequirement: "true", Command: strings.Repeat("a", 5<<20)}

	_, err = httpClientWithToken(base, "").SubmitJob(ctx, connect.NewRequest(req))
	if code := connect.CodeOf(err); code != connect.CodeResourceExhausted {
		t.Errorf("plain: code = %s, want resource_exhausted", code)
	}
	// Small on the wire, large in memory.
	zipped := v1connect.NewSchedulerServiceClient(http.DefaultClient, base, connect.WithSendGzip())
	_, err = zipped.SubmitJob(ctx, connect.NewRequest(req))
	if code := connect.CodeOf(err); code != connect.CodeResourceExhausted {
		t.Errorf("gzip: code = %s, want resource_exhausted", code)
	}
}
