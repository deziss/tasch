package daemon

import (
	"slices"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// --- Log helpers ---

// maxLogEntriesPerJob bounds the in-memory log ring for a single job. The log store was
// unbounded and never pruned, so every line of every job ever submitted stayed in master
// memory for the process lifetime.
const maxLogEntriesPerJob = 500

func (s *schedulerServer) appendLog(jobID, level, msg string) {
	entry := &pb.LogMessage{
		Timestamp: time.Now().UnixMilli(), Level: level, Message: msg, JobId: jobID,
	}
	s.logMu.Lock()
	entries := append(s.logStore[jobID], entry)
	if len(entries) > maxLogEntriesPerJob {
		// Keep the most recent window; the oldest lines are the least useful for diagnosis.
		entries = entries[len(entries)-maxLogEntriesPerJob:]
	}
	s.logStore[jobID] = entries
	// Still under logMu: a viewer subscribing now has this line in its backlog or on its channel,
	// never both and never neither. The sends below do not block.
	defer s.logMu.Unlock()

	s.subMu.Lock()
	for _, ch := range s.logChannels[jobID] {
		select {
		case ch <- entry:
		default:
		}
	}
	s.subMu.Unlock()
}

func (s *schedulerServer) StreamLogs(req *pb.LogStreamRequest, stream pb.SchedulerService_StreamLogsServer) error {
	// Logs carry job output, which routinely contains tokens and presigned URLs, so they follow
	// the same rule as the job itself.
	if _, err := s.viewableJob(stream.Context(), req.JobId); err != nil {
		return err
	}

	// Copy the backlog and subscribe in one step, so no line falls between the two, and send
	// only after letting go of the lock: every log line written anywhere needs it, and a viewer
	// that stopped reading would otherwise hold up the scheduler.
	jobID := req.JobId
	ch := make(chan *pb.LogMessage, 64)
	s.logMu.Lock()
	backlog := slices.Clone(s.logStore[jobID])
	s.subMu.Lock()
	s.logChannels[jobID] = append(s.logChannels[jobID], ch)
	s.subMu.Unlock()
	s.logMu.Unlock()

	defer func() {
		s.subMu.Lock()
		channels := s.logChannels[jobID]
		for i, c := range channels {
			if c == ch {
				s.logChannels[jobID] = append(channels[:i], channels[i+1:]...)
				break
			}
		}
		if len(s.logChannels[jobID]) == 0 {
			delete(s.logChannels, jobID)
		}
		s.subMu.Unlock()
		close(ch)
	}()

	for _, entry := range backlog {
		if err := stream.Send(entry); err != nil {
			return err
		}
	}
	for {
		select {
		case entry := <-ch:
			if err := stream.Send(entry); err != nil {
				return err
			}
		case <-stream.Context().Done():
			return nil
		case <-s.ctx.Done():
			return status.Error(codes.Unavailable, "master is shutting down")
		}
	}
}

// pruneLogs drops log buffers for jobs the scheduler no longer holds in memory.
func (s *schedulerServer) pruneLogs() {
	resident := make(map[string]bool)
	for _, job := range s.queue.ListJobs("") {
		resident[job.ID] = true
	}

	s.logMu.Lock()
	for jobID := range s.logStore {
		if !resident[jobID] {
			delete(s.logStore, jobID)
		}
	}
	s.logMu.Unlock()
}
