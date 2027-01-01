package daemon

import (
	"context"

	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// canView reports whether the caller may see a job charged to an account: its status, command, output
// and logs. Every list, count and lookup goes through it. Changing a job needs auth.CanAccessJob.
func (s *schedulerServer) canView(p *auth.Principal, owner, account string) bool {
	if auth.CanAccessJob(p, owner) {
		return true
	}
	return s.cfg.JobVisibility == config.JobVisibilityAccount &&
		p != nil && p.Role == auth.RoleUser && s.policy.IsMember(p.Name, account)
}

// viewableJob returns a job the caller may see. Any other gets the answer an unknown job ID gets, so
// that the API cannot be used to find out which jobs others have.
func (s *schedulerServer) viewableJob(ctx context.Context, jobID string) (*scheduler.Job, error) {
	job, ok := s.queue.GetJob(jobID)
	if !ok || !s.canView(auth.FromContext(ctx), job.User, job.Account) {
		return nil, auth.ErrJobForbidden(jobID)
	}
	return job, nil
}

// mayCancel returns nil if the caller may cancel a job: their own, or any for an admin. job is nil if
// there is none with that ID, which reads the same as one the caller may not see.
func (s *schedulerServer) mayCancel(p *auth.Principal, jobID string, job *scheduler.Job) error {
	if job == nil || !s.canView(p, job.User, job.Account) {
		return auth.ErrJobForbidden(jobID)
	}
	if !auth.CanAccessJob(p, job.User) {
		return status.Errorf(codes.PermissionDenied, "job %s belongs to %s; only they or an admin may cancel it", jobID, job.User)
	}
	return nil
}
