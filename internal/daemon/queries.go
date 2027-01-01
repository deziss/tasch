package daemon

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
	"github.com/deziss/tasch/internal/jobindex"
	"github.com/deziss/tasch/internal/store"
	"github.com/deziss/tasch/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// historyInterval is how often jobs that are older than job_history_days are dropped.
const historyInterval = time.Hour

// historyStart is the time from which finished jobs are listed.
func historyStart(cfg *config.Config) time.Time {
	return time.Now().Add(-time.Duration(cfg.JobHistoryDays) * 24 * time.Hour)
}

// watchQueue has the queue's changes saved and indexed. Both run under the queue's lock.
func watchQueue(queue *scheduler.GlobalScheduler, persist *store.Writer, index *jobindex.Index) {
	queue.OnJobChange = func(j *scheduler.Job) {
		persist.Job(j)
		index.Put(j)
	}
	queue.OnGroupChange = persist.Group
	queue.OnPriorityChange = index.SetPriority
	queue.OnReset = index.Reset
}

// fillIndex loads the index at startup: finished jobs from the history, the others from their records.
func fillIndex(index *jobindex.Index, db *store.Store, saved []*scheduler.Job, since time.Time) {
	began := time.Now()
	err := db.SyncHistory(saved, since)
	if err != nil {
		slog.Warn("could not complete the job history on disk; will try again at the next start", "error", err)
	}
	rows, loadErr := db.LoadHistory(since)
	if loadErr != nil {
		slog.Warn("could not read the job history", "error", loadErr)
	}
	for _, r := range rows {
		index.PutRow(r)
	}
	// The records also make up for a history that is incomplete because the disk is full.
	complete := err == nil && loadErr == nil
	for _, j := range saved {
		if !scheduler.IsTerminal(j.State) || !complete {
			index.Put(j)
		}
	}
	slog.Info("job history loaded", "finished_jobs", len(rows), "since", since.Format(time.RFC3339),
		"took", time.Since(began).Round(time.Millisecond))
}

// historyLoop drops jobs that finished too long ago from lists. Every master does so for itself.
func historyLoop(ctx context.Context, srv *schedulerServer) {
	ticker := time.NewTicker(historyInterval)
	defer ticker.Stop()
	for {
		srv.pruneHistory()
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func (s *schedulerServer) pruneHistory() {
	since := historyStart(s.cfg)
	s.index.Prune(since)
	if s.store == nil {
		return
	}
	if n, err := s.store.PruneHistory(since); err != nil {
		slog.Warn("could not prune the job history", "error", err)
	} else if n > 0 {
		slog.Info("dropped old jobs from the history", "count", n)
	}
}

// stateDeadLetter is not a state of a job. It asks for the jobs that have used up their retries.
const stateDeadLetter = "DEAD_LETTER"

// ListJobs lists what the caller may see. An unscoped list handed out every job ID, user and command
// in the cluster, which is a disclosure in itself, and made it practical to forge results and cancel
// other people's work.
func (s *schedulerServer) ListJobs(ctx context.Context, req *pb.ListJobsRequest) (*pb.ListJobsResponse, error) {
	states, err := requestedStates(req)
	if err != nil {
		return nil, err
	}
	filter := s.visibleTo(ctx)
	filter.States, filter.Search, filter.User, filter.Accounts = states, req.Search, req.UserFilter, req.Accounts
	filter.Partition, filter.Node, filter.Array, filter.Group = req.Partition, req.Node, req.ArrayId, req.GroupId
	filter.SubmittedAfter, filter.SubmittedBefore = req.SubmittedAfter, req.SubmittedBefore
	filter.FinishedAfter = req.FinishedAfter
	page := jobindex.Page{Collapse: req.Collapse, Size: int(req.PageSize), Token: req.PageToken}
	switch req.Sort {
	case pb.JobSort_JOB_SORT_NEWEST:
	case pb.JobSort_JOB_SORT_OLDEST:
		page.Sort = jobindex.Oldest
	case pb.JobSort_JOB_SORT_PRIORITY:
		page.Sort = jobindex.Priority
	case pb.JobSort_JOB_SORT_LONGEST:
		if !slices.Equal(states, []string{scheduler.StateRunning}) {
			return nil, status.Error(codes.InvalidArgument, "JOB_SORT_LONGEST needs the state RUNNING and no other")
		}
		page.Sort = jobindex.LongestRunning
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unknown sort %d", req.Sort)
	}

	index, since := s.index, filter.Since.Unix()
	if slices.Equal(states, []string{stateDeadLetter}) {
		if index, err = s.deadLetters(); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to load dead letters: %v", err)
		}
		// They are kept for ever, and whatever state they are in, all of them are listed.
		filter.Since, since = time.Time{}, 0
		filter.States = nil
		page.List = stateDeadLetter
	}
	rows, next, total, err := index.Query(filter, page)
	if errors.Is(err, jobindex.ErrBadToken) {
		return nil, status.Errorf(codes.InvalidArgument, "invalid page_token: %v", err)
	} else if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	resp := &pb.ListJobsResponse{NextPageToken: next, TotalMatching: int32(total), HistorySince: since}
	for i := range rows {
		resp.Jobs = append(resp.Jobs, jobInfo(&rows[i]))
	}
	return resp, nil
}

// requestedStates returns the states to list. An unknown one in the old state_filter matches nothing,
// as it always has.
func requestedStates(req *pb.ListJobsRequest) ([]string, error) {
	if req.StateFilter != "" {
		if len(req.States) > 0 {
			return nil, status.Error(codes.InvalidArgument, "state_filter and states may not be combined")
		}
		return []string{strings.ToUpper(req.StateFilter)}, nil
	}
	var states []string
	for _, state := range req.States {
		state = strings.ToUpper(state)
		switch state {
		case scheduler.StateQueued, scheduler.StateRunning, scheduler.StateCompleted, scheduler.StateFailed, scheduler.StateCancelled:
		case stateDeadLetter:
			if len(req.States) > 1 {
				return nil, status.Error(codes.InvalidArgument, "DEAD_LETTER may not be combined with other states")
			}
		default:
			return nil, status.Errorf(codes.InvalidArgument, "unknown state %q", state)
		}
		states = append(states, state)
	}
	return states, nil
}

// visibleTo returns a filter for every listed job the caller may see.
func (s *schedulerServer) visibleTo(ctx context.Context) jobindex.Filter {
	caller := auth.FromContext(ctx)
	return jobindex.Filter{
		Since:   historyStart(s.cfg),
		Visible: func(owner, account string) bool { return s.canView(caller, owner, account) },
	}
}

// deadLetters returns an index of the jobs that have used up their retries.
func (s *schedulerServer) deadLetters() (*jobindex.Index, error) {
	index := jobindex.New()
	if s.store == nil {
		return index, nil
	}
	jobs, err := s.store.LoadDeadLetters()
	for _, j := range jobs {
		index.Put(j)
	}
	return index, err
}

// jobInfo converts a row for the API. A time that is not set is sent as 0.
func jobInfo(r *jobindex.Result) *pb.JobInfo {
	info := &pb.JobInfo{
		JobId: r.ID, State: r.State, Command: r.Command, Requirement: r.Requirement,
		WorkerNode: r.WorkerNode, Priority: int32(r.Priority), User: r.User,
		SubmitTime: unixOrZero(r.SubmitTime), StartTime: unixOrZero(r.StartTime), EndTime: unixOrZero(r.EndTime),
		GroupId: r.GroupID, Partition: r.Partition, Account: r.Account,
		ArrayId: r.ArrayID, ArrayIndex: int32(r.ArrayIndex),
		GpusRequired: int32(r.GPUs), CpusRequired: int32(r.CPUs), MemoryRequiredMb: int32(r.MemoryMB),
		RetryCount: int32(r.RetryCount),
	}
	if t := r.Tasks; t != nil {
		info.Tasks = &pb.TaskCounts{
			Total: int32(t.Total()), Queued: int32(t.Queued), Running: int32(t.Running),
			Completed: int32(t.Completed), Failed: int32(t.Failed), Cancelled: int32(t.Cancelled),
		}
	}
	return info
}

// ClusterSummary counts the jobs the caller may see, and describes the whole cluster.
func (s *schedulerServer) ClusterSummary(ctx context.Context, _ *pb.ClusterSummaryRequest) (*pb.ClusterSummaryResponse, error) {
	if err := s.requireLeader(); err != nil {
		return nil, err
	}
	filter := s.visibleTo(ctx)
	c := s.index.Summary(filter, time.Now())
	resp := &pb.ClusterSummaryResponse{
		Queued: int32(c.Queued), Running: int32(c.Running),
		Completed: int32(c.Completed), Failed: int32(c.Failed), Cancelled: int32(c.Cancelled),
		FailedLastDay: int32(c.FailedLastDay), WaitingOverHour: int32(c.WaitingOverHour),
		HistorySince: filter.Since.Unix(),
		AllJobs:      auth.FromContext(ctx).Role == auth.RoleAdmin,
	}
	if err := s.persist.Err(); err != nil {
		resp.SavingError = err.Error()
	}
	s.nodeSummary(resp)
	return resp, nil
}
