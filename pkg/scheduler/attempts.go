package scheduler

import (
	"slices"
	"strings"
	"time"
)

// maxAttempts is how many attempts a job remembers.
const maxAttempts = 20

// maxReason is how many bytes of a reason an attempt keeps. All attempts are saved whenever the job
// changes, and the job has the last error in full.
const maxReason = 512

// What became of an attempt.
const (
	AttemptRunning   = "RUNNING"
	AttemptCompleted = "COMPLETED"
	AttemptFailed    = "FAILED"
	AttemptCancelled = "CANCELLED"
	// AttemptPreempted made room for a more urgent job.
	AttemptPreempted = "PREEMPTED"
	// AttemptLost was given up without a report from its worker, which may yet claim it back.
	AttemptLost = "LOST"
	// AttemptNotStarted was taken back before a worker confirmed that it had started.
	AttemptNotStarted = "NOT_STARTED"
)

// openAttempt records that the job's current attempt is running, as its other fields say. An
// attempt that had been given up and turns out to be running is reopened.
func (j *Job) openAttempt() {
	for i := range j.Attempts {
		a := &j.Attempts[i]
		if a.Outcome == AttemptRunning && a.Number != j.Attempt {
			// Its end went unnoticed, and the job can only run once.
			a.Outcome, a.EndTime = AttemptLost, j.StartTime
		}
	}
	current := Attempt{Number: j.Attempt, WorkerNode: j.WorkerNode, StartTime: j.StartTime, Outcome: AttemptRunning}
	if i := j.attemptIndex(); i >= 0 {
		j.Attempts[i] = current
		return
	}
	j.Attempts = append(j.Attempts, current)
	if extra := len(j.Attempts) - maxAttempts; extra > 0 {
		j.Attempts = slices.Delete(j.Attempts, 0, extra)
	}
}

// closeAttempt records how the running attempt ended. Call it while the job still says where and
// since when it ran: one dispatched by v0.11.2 has no attempt on record yet.
func (j *Job) closeAttempt(outcome, reason string, at time.Time) {
	if j.attemptIndex() < 0 {
		j.openAttempt()
	}
	a := &j.Attempts[j.attemptIndex()]
	a.Outcome, a.Reason, a.EndTime = outcome, shortReason(reason), at
}

// attemptIndex is where the current attempt is in Attempts, or -1.
func (j *Job) attemptIndex() int {
	return slices.IndexFunc(j.Attempts, func(a Attempt) bool { return a.Number == j.Attempt })
}

func shortReason(reason string) string {
	if len(reason) <= maxReason {
		return reason
	}
	// The cut may have split a character.
	return strings.ToValidUTF8(reason[:maxReason], "") + "…"
}
