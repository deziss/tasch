package daemon

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
)

// serveGRPC runs srv on a loopback port with the master's real server options.
func serveGRPC(t *testing.T, srv pb.SchedulerServiceServer, opts ...grpc.DialOption) pb.SchedulerServiceClient {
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
	return pb.NewSchedulerServiceClient(conn)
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

func TestHTTPAPIReportsPanicsAsInternal(t *testing.T) {
	m := newTestMaster(t, func(cfg *config.Config) { cfg.API.Enabled = true })
	authn, err := auth.New(m.cfg)
	if err != nil {
		t.Fatal(err)
	}
	m.queue = nil // any handler that reads the queue now panics
	base := "http://" + startHTTPAPIOnFreePort(t, m.schedulerServer, m.cfg, authn)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = httpClientWithToken(base, "").ListJobs(ctx, connect.NewRequest(&pb.ListJobsRequest{}))
	if code := connect.CodeOf(err); code != connect.CodeInternal {
		t.Fatalf("code = %s (%v), want internal", code, err)
	}
}
