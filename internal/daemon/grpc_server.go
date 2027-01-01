package daemon

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"

	"connectrpc.com/connect"
	"github.com/deziss/tasch/internal/auth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newGRPCServer builds the master's gRPC server. extra carries what depends on the
// configuration, such as transport credentials.
func newGRPCServer(authn *auth.Authenticator, extra ...grpc.ServerOption) *grpc.Server {
	opts := []grpc.ServerOption{
		// Recovery is outermost, so it also covers the interceptors after it.
		grpc.ChainUnaryInterceptor(recoverUnary, authn.UnaryInterceptor()),
		grpc.ChainStreamInterceptor(recoverStream, authn.StreamInterceptor()),
	}
	return grpc.NewServer(append(opts, extra...)...)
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
