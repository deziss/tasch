package daemon

import "github.com/deziss/tasch/internal/auth"

// canView reports whether the caller may see a job charged to an account: its status, command, output
// and logs. Every list, count and lookup goes through it. Changing a job needs auth.CanAccessJob.
func (s *schedulerServer) canView(p *auth.Principal, owner, account string) bool {
	return auth.CanAccessJob(p, owner)
}
