package daemon

import "github.com/deziss/tasch/pkg/scheduler"

// waitingReason says why no node can take a queued job now, or returns an empty string.
func (s *schedulerServer) waitingReason(job *scheduler.Job) string { return "" }
