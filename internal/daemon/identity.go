package daemon

import (
	"context"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/version"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// requireLeader refuses a call on a master that is not the leader, and names the one that is.
func (s *schedulerServer) requireLeader() error {
	if s.state.IsLeader() {
		return nil
	}
	hint := s.state.LeaderHint()
	if hint == "" {
		hint = "the leader is currently unknown; retry shortly"
	} else {
		hint = "retry against " + hint
	}
	return status.Errorf(codes.FailedPrecondition, "this master is not the leader; %s", hint)
}

// WhoAmI tells the caller who the scheduler takes them for.
func (s *schedulerServer) WhoAmI(ctx context.Context, _ *pb.WhoAmIRequest) (*pb.WhoAmIResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	p := auth.FromContext(ctx)
	return &pb.WhoAmIResponse{
		Name:          p.Name,
		Role:          string(p.Role),
		AuthEnabled:   s.cfg.Auth.Enabled,
		Accounts:      s.policy.AccountsOf(p.Name),
		Version:       version.Version,
		JobVisibility: s.cfg.JobVisibility,
	}, nil
}
