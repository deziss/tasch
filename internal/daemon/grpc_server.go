package daemon

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"connectrpc.com/connect"
	"github.com/deziss/tasch/internal/auth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

const (
	// maxRequestBytes bounds one request on either API. It has to hold a worker's result, whose
	// output is capped at 3 MiB by default.
	maxRequestBytes = 4 << 20
	// maxStreamsPerConn bounds the requests one client connection may have open at once.
	maxStreamsPerConn = 256
)

// newGRPCServer builds the master's gRPC server. extra carries what depends on the
// configuration, such as transport credentials.
func newGRPCServer(authn *auth.Authenticator, extra ...grpc.ServerOption) *grpc.Server {
	opts := []grpc.ServerOption{
		// Workers hold one idle stream and ping it every 30 seconds to notice a dead master. The
		// default policy allows one ping per five minutes and closes the connection otherwise.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime: 5 * time.Second, PermitWithoutStream: true,
		}),
		// And the reverse: notice a worker that vanished without closing its connection.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time: 30 * time.Second, Timeout: 10 * time.Second,
		}),
		grpc.MaxRecvMsgSize(maxRequestBytes),
		grpc.MaxConcurrentStreams(maxStreamsPerConn),
		// Recovery is outermost, so it also covers the interceptors after it.
		grpc.ChainUnaryInterceptor(recoverUnary, authn.UnaryInterceptor()),
		grpc.ChainStreamInterceptor(recoverStream, authn.StreamInterceptor()),
	}
	return grpc.NewServer(append(opts, extra...)...)
}

// grpcStopTimeout bounds how long shutdown waits for requests in flight.
const grpcStopTimeout = 10 * time.Second

// stopGRPC lets requests in flight finish, then closes whatever is left. GracefulStop alone
// waits forever for a stream whose client never hangs up.
func stopGRPC(s *grpc.Server, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		s.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("requests still open at shutdown, closing them", "waited", timeout)
		s.Stop()
		<-done
	}
}

// gRPC does not recover a handler's panic, so one bad request would end the master and every
// other request with it.
func recoverUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			resp, err = nil, panicError(info.FullMethod, r)
		}
	}()
	return next(ctx, req)
}

func recoverStream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = panicError(info.FullMethod, r)
		}
	}()
	return next(srv, stream)
}

// recoverConnect is the same for the HTTP API.
func recoverConnect(_ context.Context, spec connect.Spec, _ http.Header, r any) error {
	return connectError(panicError(spec.Procedure, r))
}

// panicError logs a recovered panic in full and returns an error that reveals none of it.
func panicError(method string, r any) error {
	slog.Error("request handler panicked", "method", method, "panic", r, "stack", string(debug.Stack()))
	return status.Error(codes.Internal, "internal error; see the master's log")
}
