package scheduler

import (
	"container/heap"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// Job states
// Dependency modes: which outcome of a dependency releases the job that waits on it.
const (
	DependAfterOK    = "afterok"    // the dependency must have succeeded
	DependAfterAny   = "afterany"   // any terminal outcome will do
	DependAfterNotOK = "afternotok" // the dependency must have failed or been cancelled
)

const (
	StateQueued    = "QUEUED"
	StateRunning   = "RUNNING"
	StateCompleted = "COMPLETED"
	StateFailed    = "FAILED"
	StateCancelled = "CANCELLED"
)

// Job represents a single unit of work in the scheduler queue.
type Job struct {
	ID              string    `json:"id"`
	Requirement     string    `json:"requirement"`
	Command         string    `json:"command"`
	SubmitTime      time.Time `json:"submit_time"`
	Priority        int       `json:"priority"` // Lower integer = higher priority
	User            string    `json:"user"`
	WalltimeSeconds int       `json:"walltime_seconds"` // Max execution time; 0 = no limit

	// GPU and resource fields
	GPUsRequired     int               `json:"gpus_required"`
	CPUsRequired     int               `json:"cpus_required"`
	MemoryRequiredMB int               `json:"memory_required_mb"`
	EnvVars          map[string]string `json:"env_vars,omitempty"`

	// Retry
	MaxRetries int `json:"max_retries"`
	RetryCount int `json:"retry_count"`
	// NotBefore is when a job waiting to retry may start. It is saved with the job so the wait
	// survives a restart, and is zero for a job that is not waiting.
	NotBefore time.Time `json:"not_before,omitzero"`

	// Distributed job group
	GroupID string `json:"group_id,omitempty"`

	// Partition is the pool of nodes this job may run on, and Account is the group its usage is
	// charged to. Both are resolved once at submit, not looked up at dispatch: the answer must
	// not change under a job because someone edited the configuration while it queued.
	Partition string `json:"partition,omitempty"`
	Account   string `json:"account,omitempty"`

	// DependsOn lists jobs that must reach a terminal state before this one may start, and
	// DependencyMode says which outcome counts: "afterok" (the default) needs them to have
	// succeeded, "afterany" accepts any outcome, "afternotok" needs them to have failed — which
	// is how a cleanup or notification step is expressed.
	//
	// A dependency must already exist when the job is submitted. That rule is what makes cycles
	// impossible: a job can only ever point backwards in submission order, so no chain can close
	// on itself and nothing has to detect one.
	DependsOn      []string `json:"depends_on,omitempty"`
	DependencyMode string   `json:"dependency_mode,omitempty"`

	// Array membership. An array job is submitted once and expands into one job per index, all
	// sharing ArrayID. ArrayMaxConcurrent throttles how many of them run at a time — the point
	// of an array over a loop of submissions is that the scheduler, not the user, decides how
	// fast a thousand tasks are allowed to hit the cluster.
	ArrayID            string `json:"array_id,omitempty"`
	ArrayIndex         int    `json:"array_index,omitempty"`
	ArrayMaxConcurrent int    `json:"array_max_concurrent,omitempty"`
	// ArraySpec is the specification as submitted, such as "1-100%5", so the array can be run again.
	ArraySpec string `json:"array_spec,omitempty"`

	// Runtime state
	State      string    `json:"state"`
	WorkerNode string    `json:"worker_node"`
	StartTime  time.Time `json:"start_time"`
	EndTime    time.Time `json:"end_time"`
	Output     string    `json:"output"`
	Error      string    `json:"error"`

	// Internal tracking for heap
	index int

	// BasePriority is the priority the submitter asked for, before any fairshare penalty. It is
	// kept so the penalty can be recomputed while a job waits without compounding on itself.
	BasePriority int `json:"base_priority,omitempty"`

	// Attempt increments on every dispatch. It is the fencing token: a result carrying an
	// older attempt belongs to a superseded dispatch and must be ignored, or a late report
	// from a previously targeted worker releases the allocation of whichever node is running
	// the job now.
	Attempt int64 `json:"attempt,omitempty"`

	// AwaitingStart is set from the dispatch until the worker says it has started the job. If the
	// master restarts in between, the dispatch may never have been sent.
	AwaitingStart bool `json:"awaiting_start,omitempty"`

	// Attempts is what became of the last maxAttempts dispatches, oldest first.
	Attempts []Attempt `json:"attempts,omitempty"`
}

// Attempt is one dispatch of a job.
type Attempt struct {
	Number     int64     `json:"number"`
	WorkerNode string    `json:"worker_node"`
	StartTime  time.Time `json:"start_time"`
	EndTime    time.Time `json:"end_time,omitzero"`
	Outcome    string    `json:"outcome"` // RUNNING, COMPLETED, FAILED, CANCELLED, PREEMPTED, LOST or NOT_STARTED
	Reason     string    `json:"reason,omitempty"`
}

// JobGroup represents a distributed training job spanning multiple nodes.
type JobGroup struct {
	GroupID     string    `json:"group_id"`
	JobIDs      []string  `json:"job_ids"`
	NumNodes    int       `json:"num_nodes"`
	GPUsPerNode int       `json:"gpus_per_node"`
	MasterPort  int       `json:"master_port"`
	State       string    `json:"state"` // PENDING, RUNNING, COMPLETED, FAILED
	CreatedAt   time.Time `json:"created_at"`
}

// Copy returns a deep copy of the Job.
func (j *Job) Copy() *Job {
	if j == nil {
		return nil
	}
	copied := *j
	if j.EnvVars != nil {
		copied.EnvVars = make(map[string]string, len(j.EnvVars))
		for k, v := range j.EnvVars {
			copied.EnvVars[k] = v
		}
	}
	if j.DependsOn != nil {
		copied.DependsOn = make([]string, len(j.DependsOn))
		copy(copied.DependsOn, j.DependsOn)
	}
	copied.Attempts = slices.Clone(j.Attempts)
	return &copied
}

// Copy returns a deep copy of the JobGroup.
func (g *JobGroup) Copy() *JobGroup {
	if g == nil {
		return nil
	}
	copied := *g
	if g.JobIDs != nil {
		copied.JobIDs = make([]string, len(g.JobIDs))
		copy(copied.JobIDs, g.JobIDs)
	}
	return &copied
}

// JobQueue implements heap.Interface and holds Jobs.
type JobQueue []*Job

func (jq JobQueue) Len() int { return len(jq) }

func (jq JobQueue) Less(i, j int) bool {
	if jq[i].Priority == jq[j].Priority {
		return jq[i].SubmitTime.Before(jq[j].SubmitTime)
	}
	return jq[i].Priority < jq[j].Priority
}

func (jq JobQueue) Swap(i, j int) {
	jq[i], jq[j] = jq[j], jq[i]
	jq[i].index = i
	jq[j].index = j
}

func (jq *JobQueue) Push(x interface{}) {
	n := len(*jq)
	item := x.(*Job)
	item.index = n
	*jq = append(*jq, item)
}

func (jq *JobQueue) Pop() interface{} {
	old := *jq
	n := len(old)
	item := old[n-1]
	old[n-1] = nil
	item.index = -1
	*jq = old[0 : n-1]
	return item
}

// GlobalScheduler manages the job queue, job state, and job groups.
type GlobalScheduler struct {
	mu           sync.Mutex
	queue        JobQueue
	jobs         map[string]*Job
	groups       map[string]*JobGroup
	MaxQueueSize int // 0 = unlimited

	// Persistence hooks. They run while mu is held, in the order the changes happen, and each
	// gets its own snapshot. Called after unlocking, two changes to one job could reach the hook
	// in the wrong order, and the older state was then saved over the newer one.
	//
	// A hook must therefore return quickly, and must not block or call back into the scheduler:
	// anything that waits for mu, here or in another goroutine the hook waits on, deadlocks.
	// Set both before the scheduler is in use.
	OnJobChange   func(job *Job)
	OnGroupChange func(group *JobGroup)

	// Two changes that touch many jobs at once and are not saved one by one. Both are optional and
	// follow the rules above. OnPriorityChange reports a recalculated fair-share penalty. OnReset
	// gets all jobs after a replica has loaded a snapshot, and must not keep or change them.
	OnPriorityChange func(jobID string, priority int)
	OnReset          func(jobs []*Job)
}

// NewGlobalScheduler initializes a new Global Scheduler.
func NewGlobalScheduler() *GlobalScheduler {
	gs := &GlobalScheduler{
		queue:  make(JobQueue, 0),
		jobs:   make(map[string]*Job),
		groups: make(map[string]*JobGroup),
	}
	heap.Init(&gs.queue)
	return gs
}

// Enqueue adds a job to the priority queue with QUEUED state.
// Returns error if queue is full.
func (gs *GlobalScheduler) Enqueue(job *Job) error {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if gs.MaxQueueSize > 0 && gs.queue.Len() >= gs.MaxQueueSize {
		return fmt.Errorf("%w (%d jobs)", ErrQueueFull, gs.MaxQueueSize)
	}
	// Reject a duplicate ID rather than overwriting. Both gs.jobs and the BoltDB bucket were
	// last-write-wins, so a collision silently cross-linked two users' jobs: results, logs, and
	// resource releases landed on the wrong one.
	if _, exists := gs.jobs[job.ID]; exists {
		return fmt.Errorf("job %s %w", job.ID, ErrJobExists)
	}
	job.State = StateQueued
	gs.jobs[job.ID] = job
	heap.Push(&gs.queue, job)
	gs.notifyJobChangeLocked(job)
	return nil
}

// Dequeue removes and returns the highest priority job.
func (gs *GlobalScheduler) Dequeue() *Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if gs.queue.Len() == 0 {
		return nil
	}
	return heap.Pop(&gs.queue).(*Job).Copy()
}

// DequeueIf pops the highest-priority job, but only if match reports true for it.
//
// The test and the pop happen under one lock. Callers previously did this as a Peek, then some
// matching work, then a Dequeue — three separate lock acquisitions — so a job submitted or
// cancelled in between changed the head, and the Dequeue returned a job that had never been
// matched against the node it was about to be sent to.
//
// match runs while the queue lock is held; keep it as short as the matching allows.
func (gs *GlobalScheduler) DequeueIf(match func(job *Job) bool) *Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if gs.queue.Len() == 0 {
		return nil
	}
	if !match(gs.queue[0].Copy()) {
		return nil
	}
	return heap.Pop(&gs.queue).(*Job).Copy()
}

// Peek returns the highest priority job without removing it.
func (gs *GlobalScheduler) Peek() *Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if gs.queue.Len() == 0 {
		return nil
	}
	return gs.queue[0].Copy()
}

// QueueLen returns the number of jobs currently in the queue.
func (gs *GlobalScheduler) QueueLen() int {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	return gs.queue.Len()
}

// Backfill finds the first queued job that satisfies matchFunc,
// removes it from the queue, and returns it.
func (gs *GlobalScheduler) Backfill(matchFunc func(job *Job) bool) *Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	for i, job := range gs.queue {
		if matchFunc(job.Copy()) {
			heap.Remove(&gs.queue, i)
			return job.Copy()
		}
	}
	return nil
}

// FindQueued returns a copy of the first queued job satisfying match, without removing it.
//
// Selection and removal are separate because the removal has to be replicated as a decision
// about a specific job: the predicate closes over live cluster state and cannot travel in a log
// entry.
func (gs *GlobalScheduler) FindQueued(match func(job *Job) bool) *Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	arrayRunning := gs.arrayRunningLocked()
	for _, job := range gs.queue {
		// Eligibility is checked here rather than left to the caller's predicate because the
		// caller cannot see it: dependencies and array throttles are properties of the queue as
		// a whole, not of the job in isolation.
		if eligible, _ := gs.eligibilityLocked(job, arrayRunning); eligible != EligibleNow {
			continue
		}
		if match(job.Copy()) {
			return job.Copy()
		}
	}
	return nil
}

// RemoveByID removes a QUEUED job from the queue by ID and returns it.
func (gs *GlobalScheduler) RemoveByID(jobID string) *Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok || job.State != StateQueued {
		return nil
	}
	if job.index >= 0 && job.index < gs.queue.Len() {
		heap.Remove(&gs.queue, job.index)
	}
	return job.Copy()
}

// Cancel removes a job from the queue if QUEUED, or marks it CANCELLED if RUNNING.
func (gs *GlobalScheduler) Cancel(jobID string) (*Job, bool) { return gs.CancelFor(jobID, "") }

// CancelFor is Cancel with the reason to record on the attempt it ends.
func (gs *GlobalScheduler) CancelFor(jobID, reason string) (*Job, bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()

	job, exists := gs.jobs[jobID]
	if !exists {
		return nil, false
	}
	if job.State != StateQueued && job.State != StateRunning {
		return job.Copy(), false
	}
	if job.State == StateQueued && job.index >= 0 && job.index < gs.queue.Len() {
		heap.Remove(&gs.queue, job.index)
	}
	now := time.Now()
	if job.State == StateRunning {
		job.closeAttempt(AttemptCancelled, reason, now)
	}
	job.State = StateCancelled
	job.NotBefore = time.Time{}
	job.EndTime = now
	gs.notifyJobChangeLocked(job)
	return job.Copy(), true
}

// Requeue resets the job's runtime fields and enqueues it again.
func (gs *GlobalScheduler) Requeue(jobID string, incrementRetry bool) (*Job, error) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok {
		return nil, ErrJobNotFound
	}
	// A job already sitting in the heap must not be pushed onto it a second time. Two heap
	// entries share one *Job, so job.index names only one of them: a later heap.Remove using
	// that index evicts an unrelated job, which is then silently lost while still marked
	// QUEUED. Duplicate result reports made this reachable in practice.
	if job.State == StateQueued {
		return nil, fmt.Errorf("job %s %w", jobID, ErrAlreadyQueued)
	}
	if job.State == StateCancelled {
		return nil, fmt.Errorf("job %s %w", jobID, ErrJobCancelled)
	}
	if job.State == StateRunning {
		job.closeAttempt(AttemptNotStarted, "", time.Now())
	}
	if incrementRetry {
		job.RetryCount++
	}
	job.State = StateQueued
	job.WorkerNode = ""
	job.StartTime = time.Time{}
	job.EndTime = time.Time{}
	job.Output = ""
	job.Error = ""
	job.index = -1 // Reset heap index

	heap.Push(&gs.queue, job)
	gs.notifyJobChangeLocked(job)
	return job.Copy(), nil
}

// notifyJobChangeLocked reports a job's new state to the persistence hook. Callers hold mu and
// call it before releasing it. The hook gets a copy, never the live *Job: it hands the value to
// another goroutine that marshals it while the scheduler keeps changing the original.
func (gs *GlobalScheduler) notifyJobChangeLocked(job *Job) {
	if gs.OnJobChange != nil {
		gs.OnJobChange(job.Copy())
	}
}

// notifyGroupChangeLocked is notifyJobChangeLocked for a group.
func (gs *GlobalScheduler) notifyGroupChangeLocked(group *JobGroup) {
	if gs.OnGroupChange != nil {
		gs.OnGroupChange(group.Copy())
	}
}

// RestoreRunning re-inserts a job that was RUNNING when the master stopped, without touching
// its state.
//
// The job is not queued: it is presumed to still be executing on its worker, and stays RUNNING
// until either that worker reconnects and claims it or the grace period expires.
func (gs *GlobalScheduler) RestoreRunning(job *Job) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job.index = -1
	gs.jobs[job.ID] = job
}

// Restore loads the jobs saved by an earlier run. Call it before the scheduler is in use.
//
// It is not Enqueue. These jobs were accepted already, so MaxQueueSize does not apply: lowering it
// must not drop them. No hook runs, because nothing changed. Finished jobs are loaded too, since a
// job waiting on one needs to know how it ended.
func (gs *GlobalScheduler) Restore(jobs []*Job) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	for _, saved := range jobs {
		if _, tracked := gs.jobs[saved.ID]; tracked {
			continue // what is in memory is newer, and may already be in the heap
		}
		job := saved.Copy()
		job.index = -1
		gs.jobs[job.ID] = job
		if job.State == StateQueued {
			heap.Push(&gs.queue, job)
		}
	}
}

// Errors of jobs that were given up without a report from their worker. AdoptRunning recognises
// them, also in records and log entries written by earlier versions, so they must not change.
const (
	LostWithWorker = "worker node lost"
	LostInRestart  = "lost when the master restarted; no worker claimed it"
)

// AdoptRunning restores a job to RUNNING on a node, as reported by a worker after a master
// restart.
//
// It is deliberately not MarkRunning: no new attempt is allocated, because the dispatch that
// started this job already happened and its fencing token must be preserved — the worker will
// report its result carrying that token, and a fresh one would make the result look stale and
// get it discarded.
//
// Returns false if the job is unknown, or if the claimed attempt is known to have ended, so a
// worker reporting stale work cannot resurrect a job a user has since cancelled.
func (gs *GlobalScheduler) AdoptRunning(jobID, workerNode string, attempt int64, startTime time.Time) bool {
	gs.mu.Lock()
	defer gs.mu.Unlock()

	job, ok := gs.jobs[jobID]
	if !ok {
		return false
	}
	if job.State == StateCancelled || job.State == StateCompleted {
		return false
	}
	// A failure that was only assumed is taken back when the worker turns out to be alive. One
	// that was reported is final: the worker is merely still waiting to hear that it arrived.
	if job.State == StateFailed && job.Error != LostWithWorker && job.Error != LostInRestart {
		return false
	}
	// The job has been given to another worker since. Two of them must not run it.
	if attempt < job.Attempt {
		return false
	}
	// The claimed attempt has failed, and the job waits for its retry. Adopting it would count the
	// same failure twice.
	if !job.NotBefore.IsZero() && attempt == job.Attempt {
		return false
	}
	// A job the worker claims must not still be sitting in the queue.
	if job.State == StateQueued && job.index >= 0 && job.index < gs.queue.Len() {
		heap.Remove(&gs.queue, job.index)
	}

	job.State = StateRunning
	job.AwaitingStart = false
	job.WorkerNode = workerNode
	job.NotBefore = time.Time{}
	job.Output = ""
	job.Error = ""
	job.EndTime = time.Time{}
	if attempt > job.Attempt {
		job.Attempt = attempt
	}
	if !startTime.IsZero() {
		job.StartTime = startTime
	} else if job.StartTime.IsZero() {
		job.StartTime = time.Now()
	}
	job.openAttempt()
	gs.notifyJobChangeLocked(job)
	return true
}

// MarkRunning transitions a job to RUNNING state, returning the dispatch attempt number.
//
// ok is false for an unknown job and for one that was cancelled after being dequeued; callers
// must not dispatch in that case. The attempt increments on every successful transition and
// must be carried through the dispatch and echoed back in the result.
func (gs *GlobalScheduler) MarkRunning(jobID, workerNode string) (attempt int64, ok bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	// Dequeue pops a job without changing its state, so a cancel can land between the pop and
	// this call. Overwriting CANCELLED with RUNNING loses the cancellation entirely: the user
	// is told the job was cancelled, no cancel is ever published to a worker, and the job runs
	// to completion anyway.
	if !ok || job.State == StateCancelled {
		return 0, false
	}
	job.State = StateRunning
	job.AwaitingStart = true
	job.WorkerNode = workerNode
	job.StartTime = time.Now()
	job.Attempt++
	// What a failed attempt left behind describes that attempt, not this one.
	job.NotBefore = time.Time{}
	job.EndTime = time.Time{}
	job.Output = ""
	job.Error = ""
	job.openAttempt()
	gs.notifyJobChangeLocked(job)
	return job.Attempt, true
}

// ConfirmStart records that the worker has started the given attempt.
func (gs *GlobalScheduler) ConfirmStart(jobID string, attempt int64) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok || job.State != StateRunning || job.Attempt != attempt || !job.AwaitingStart {
		return
	}
	job.AwaitingStart = false
	gs.notifyJobChangeLocked(job)
}

// Retry puts a job whose current attempt failed back in the queue, to start no earlier than
// notBefore.
//
// It is one step so that the job is never seen, or saved, as FAILED in between: the jobs waiting
// on it would be failed as unreachable, and a restart would lose the retry. The attempt must be
// the one running now, so a late or repeated report cannot use up a retry. The output and error
// stay on the job while it waits, to show why it is being retried.
func (gs *GlobalScheduler) Retry(jobID string, attempt int64, notBefore time.Time, output, errMsg string) (*Job, bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok || job.State != StateRunning || job.Attempt != attempt {
		return nil, false
	}
	job.closeAttempt(AttemptFailed, errMsg, time.Now())
	job.State = StateQueued
	job.RetryCount++
	job.NotBefore = notBefore
	job.WorkerNode = ""
	job.StartTime = time.Time{}
	job.EndTime = time.Time{}
	job.Output = output
	job.Error = errMsg
	heap.Push(&gs.queue, job)
	gs.notifyJobChangeLocked(job)
	return job.Copy(), true
}

// RequeueRunningJob transitions a RUNNING job back to QUEUED state and pushes it back onto the heap.
// It does so only if the given attempt is the one running; 0 stands for any. The outcome and reason
// are what to record on that attempt.
func (gs *GlobalScheduler) RequeueRunningJob(jobID string, attempt int64, outcome, reason string) (*Job, bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok || job.State != StateRunning || (attempt != 0 && job.Attempt != attempt) {
		return nil, false
	}
	job.closeAttempt(outcome, reason, time.Now())
	job.State = StateQueued
	job.WorkerNode = ""
	job.StartTime = time.Time{}
	heap.Push(&gs.queue, job)
	gs.notifyJobChangeLocked(job)
	return job.Copy(), true
}

// MarkCompleted ends a RUNNING job as COMPLETED or FAILED. In any other state it does nothing: a
// queued job would stay on the heap, where it can block the jobs behind it for good.
func (gs *GlobalScheduler) MarkCompleted(jobID string, success bool, output, errMsg string) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if job, ok := gs.jobs[jobID]; ok && job.State == StateRunning {
		gs.completeLocked(job, success, output, errMsg)
	}
}

// FailAttempt fails a job if the given attempt is still the one running, and reports whether it was.
func (gs *GlobalScheduler) FailAttempt(jobID string, attempt int64, errMsg string) bool {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok || job.State != StateRunning || job.Attempt != attempt {
		return false
	}
	gs.completeLocked(job, false, "", errMsg)
	return true
}

func (gs *GlobalScheduler) completeLocked(job *Job, success bool, output, errMsg string) {
	outcome := AttemptFailed
	job.State = StateFailed
	if success {
		outcome = AttemptCompleted
		job.State = StateCompleted
	} else if errMsg == LostWithWorker || errMsg == LostInRestart {
		outcome = AttemptLost
	}
	job.Output = output
	job.Error = errMsg
	job.EndTime = time.Now()
	job.closeAttempt(outcome, errMsg, job.EndTime)
	gs.notifyJobChangeLocked(job)
}

// GetJob returns a job by ID.
func (gs *GlobalScheduler) GetJob(jobID string) (*Job, bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	job, ok := gs.jobs[jobID]
	if !ok {
		return nil, false
	}
	return job.Copy(), true
}

// ListJobs returns all tracked jobs, optionally filtered by state.
func (gs *GlobalScheduler) ListJobs(stateFilter string) []*Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	var result []*Job
	for _, job := range gs.jobs {
		if stateFilter == "" || job.State == stateFilter {
			result = append(result, job.Copy())
		}
	}
	return result
}

// RunningJobs returns all jobs currently in RUNNING state.
func (gs *GlobalScheduler) RunningJobs() []*Job {
	return gs.ListJobs(StateRunning)
}

// RunningJobsOnNode returns all RUNNING jobs assigned to a specific worker node.
//
// The comparison ignores case. A job's worker_node is whatever the master called the node when it
// dispatched — a gossip name derived from the host's own hostname — while the caller today is
// almost always an operator who cordoned or drained the node by typing its name. On a mixed-OS
// cluster those two spellings differ (Windows reports an upper-case NETBIOS name), and an exact
// comparison made drain report "0 jobs cancelled" for a node that was in fact busy.
func (gs *GlobalScheduler) RunningJobsOnNode(nodeName string) []*Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	var result []*Job
	for _, job := range gs.jobs {
		if job.State == StateRunning && strings.EqualFold(job.WorkerNode, nodeName) {
			result = append(result, job.Copy())
		}
	}
	return result
}

// IsTerminal reports whether a state is final.
func IsTerminal(state string) bool {
	return state == StateCompleted || state == StateFailed || state == StateCancelled
}

// PruneTerminal drops finished jobs that ended more than maxAge ago, returning how many went.
//
// Nothing ever left gs.jobs, so the map grew for the master's lifetime with every job ever
// submitted — each retaining its full captured output. That is both an unbounded memory leak
// and a latency problem: RunningJobs and ListJobs walk this map under the global lock, and the
// dispatch loop calls RunningJobs once a second.
//
// Pruning only affects the in-memory view. The database keeps the durable history, and
// GetJobStatus already falls back to it for a job that is no longer resident.
//
// A job that a queued one depends on stays, however old: an unknown dependency counts as
// satisfied, so dropping a failed one would release the job that must not run after it.
func (gs *GlobalScheduler) PruneTerminal(maxAge time.Duration) int {
	cutoff := time.Now().Add(-maxAge)

	gs.mu.Lock()
	defer gs.mu.Unlock()

	// Collected up front, so that pruning does not search the queue once per finished job.
	needed := make(map[string]bool)
	for _, job := range gs.jobs {
		if job.State == StateQueued {
			for _, id := range job.DependsOn {
				needed[id] = true
			}
		}
	}

	pruned := 0
	for id, job := range gs.jobs {
		if !IsTerminal(job.State) || needed[id] {
			continue
		}
		// A terminal job with no end time is malformed; treat it as prunable.
		if !job.EndTime.IsZero() && job.EndTime.After(cutoff) {
			continue
		}
		delete(gs.jobs, id)
		pruned++
	}
	return pruned
}

// --- Job Group Management ---

// RegisterGroup registers a new job group for distributed training.
func (gs *GlobalScheduler) RegisterGroup(g *JobGroup) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.groups[g.GroupID] = g
	gs.notifyGroupChangeLocked(g)
}

// GetGroup returns a job group by ID.
func (gs *GlobalScheduler) GetGroup(groupID string) (*JobGroup, bool) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	g, ok := gs.groups[groupID]
	if !ok {
		return nil, false
	}
	return g.Copy(), true
}

// PendingGroups returns all groups in PENDING state.
func (gs *GlobalScheduler) PendingGroups() []*JobGroup {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	var result []*JobGroup
	for _, g := range gs.groups {
		if g.State == "PENDING" {
			result = append(result, g.Copy())
		}
	}
	return result
}

// SetGroupState updates a group's state.
func (gs *GlobalScheduler) SetGroupState(groupID, state string) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	if g, ok := gs.groups[groupID]; ok {
		g.State = state
		gs.notifyGroupChangeLocked(g)
	}
}

// ReprioritizeQueued recomputes the priority of every queued job and restores heap order.
//
// The fairshare penalty was applied once, at submission, and frozen into the job. A user who
// filled the queue and only then became the heaviest consumer kept their whole backlog at the
// priority it was submitted with, so fairshare had no effect on exactly the case it exists for.
//
// penaltyFor receives a job and returns its new penalty; base priority is preserved separately
// on the job so penalties do not compound across calls.
func (gs *GlobalScheduler) ReprioritizeQueued(penaltyFor func(job *Job) int) int {
	gs.mu.Lock()
	defer gs.mu.Unlock()

	changed := 0
	for _, job := range gs.queue {
		want := job.BasePriority + penaltyFor(job)
		if want != job.Priority {
			job.Priority = want
			changed++
			if gs.OnPriorityChange != nil {
				gs.OnPriorityChange(job.ID, want)
			}
		}
	}
	if changed > 0 {
		// Priorities moved arbitrarily, so rebuild rather than sifting individual entries.
		heap.Init(&gs.queue)
	}
	return changed
}

// ListGroups returns a copy of every registered job group.
func (gs *GlobalScheduler) ListGroups() []*JobGroup {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	out := make([]*JobGroup, 0, len(gs.groups))
	for _, g := range gs.groups {
		out = append(out, g.Copy())
	}
	return out
}

// Reset replaces all scheduler state, rebuilding the queue from the supplied jobs.
//
// Used when a replica loads a snapshot: the heap is derived from the job set rather than being
// part of the snapshot, since its internal array order is an implementation detail and would
// otherwise have to stay byte-identical across replicas.
func (gs *GlobalScheduler) Reset(jobs []*Job, groups []*JobGroup) {
	gs.mu.Lock()
	defer gs.mu.Unlock()

	gs.jobs = make(map[string]*Job, len(jobs))
	gs.groups = make(map[string]*JobGroup, len(groups))
	gs.queue = make(JobQueue, 0, len(jobs))

	for _, job := range jobs {
		restored := job.Copy()
		restored.index = -1
		gs.jobs[restored.ID] = restored
		if restored.State == StateQueued {
			gs.queue = append(gs.queue, restored)
		}
	}
	heap.Init(&gs.queue)

	for _, g := range groups {
		gs.groups[g.GroupID] = g.Copy()
	}
	if gs.OnReset != nil {
		gs.OnReset(jobs)
	}
}

// --- Fairshare ---

// FairshareWeights convert a job's resources into billable usage.
//
// Usage was previously raw wall-clock seconds, so a job holding 64 GPUs accrued exactly as much
// as one holding a single CPU core. A user could saturate the cluster's accelerators and be
// charged the same as someone running `sleep`. These weights are the equivalent of Slurm's TRES
// billing: a GPU-second costs far more than a CPU-second because the GPU is what is scarce.
type FairshareWeights struct {
	PerCPUSecond    float64
	PerGPUSecond    float64
	PerGBHourMemory float64
}

// DefaultFairshareWeights charges a GPU-second like 32 CPU-seconds, reflecting how much scarcer
// accelerators are on the clusters Tasch targets.
func DefaultFairshareWeights() FairshareWeights {
	return FairshareWeights{PerCPUSecond: 1, PerGPUSecond: 32, PerGBHourMemory: 0.25}
}

// FairshareCalculator assesses a user's priority penalty based on past usage.
//
// The penalty is derived from a user's *share* of recent cluster usage rather than an absolute
// number of seconds. A share is scale-invariant: it means the same thing on a two-node cluster
// and a two-hundred-node one, whereas the previous `seconds/100` produced no useful penalty at
// all on a small cluster and an overwhelming one on a large busy cluster.
type FairshareCalculator struct {
	mu        sync.Mutex
	UserUsage map[string]float64

	// Weights and MaxPenalty are set once at construction.
	Weights    FairshareWeights
	MaxPenalty int
}

// NewFairshareCalculator creates a new calculator.
func NewFairshareCalculator() *FairshareCalculator {
	return &FairshareCalculator{
		UserUsage:  make(map[string]float64),
		Weights:    DefaultFairshareWeights(),
		MaxPenalty: DefaultMaxFairsharePenalty,
	}
}

// RecordUsage adds a completed job's billable usage to a user's account.
//
// seconds is the job's wall-clock duration; the remaining arguments are what it held for that
// duration.
func (fc *FairshareCalculator) RecordUsage(user string, seconds float64, cpus, gpus, memMB int) {
	if seconds <= 0 {
		return
	}
	w := fc.Weights

	// A job that reserved nothing explicitly still consumed a machine, so bill it as one core
	// rather than as free.
	billableCPUs := float64(cpus)
	if billableCPUs <= 0 {
		billableCPUs = 1
	}

	units := seconds * billableCPUs * w.PerCPUSecond
	units += seconds * float64(gpus) * w.PerGPUSecond
	units += (seconds / 3600) * (float64(memMB) / 1024) * w.PerGBHourMemory

	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.UserUsage[user] += units
}

// DefaultMaxFairsharePenalty bounds how much fairshare can add to a job's priority number.
// Priority is "lower is better", so this is how far a heavy user's jobs can be pushed back.
const DefaultMaxFairsharePenalty = 50

// fairshareForgetThreshold is the usage below which an account is dropped entirely.
const fairshareForgetThreshold = 0.001

// Snapshot returns a copy of the usage map, safe to marshal from another goroutine.
//
// UserUsage is exported and was previously handed to the persistence layer directly. Because
// RecordUsage writes it under fc.mu while the 60s persistence tick marshaled it without the
// lock, any job completing during that tick crashed the master with an unrecoverable
// "concurrent map read and map write" fatal error.
func (fc *FairshareCalculator) Snapshot() map[string]float64 {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	out := make(map[string]float64, len(fc.UserUsage))
	for user, usage := range fc.UserUsage {
		out[user] = usage
	}
	return out
}

// Restore replaces the usage map, e.g. from persisted state at startup.
func (fc *FairshareCalculator) Restore(usage map[string]float64) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	fc.UserUsage = make(map[string]float64, len(usage))
	for user, u := range usage {
		fc.UserUsage[user] = u
	}
}

// CalculatePenalty returns the priority penalty for a user, from 0 to MaxPenalty.
//
// The penalty scales with the user's share of total recent usage, so it reflects how much of
// the cluster they have been taking relative to everyone else. When one user is alone on the
// cluster their share is 1 and everyone gets the same penalty — which is correct, since
// fairshare only orders users against each other.
func (fc *FairshareCalculator) CalculatePenalty(user string) int {
	fc.mu.Lock()
	defer fc.mu.Unlock()

	usage, exists := fc.UserUsage[user]
	if !exists || usage <= 0 {
		return 0
	}

	var total float64
	for _, u := range fc.UserUsage {
		total += u
	}
	if total <= 0 {
		return 0
	}

	maxPenalty := fc.MaxPenalty
	if maxPenalty <= 0 {
		maxPenalty = DefaultMaxFairsharePenalty
	}
	return int((usage / total) * float64(maxPenalty))
}

// DecayUsage reduces all usage by a factor, ageing out old activity.
func (fc *FairshareCalculator) DecayUsage(factor float64) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	for user, usage := range fc.UserUsage {
		decayed := usage * factor
		// Drop accounts that have decayed to nothing, so a cluster that has seen many one-off
		// users does not accumulate entries forever.
		if decayed < fairshareForgetThreshold {
			delete(fc.UserUsage, user)
			continue
		}
		fc.UserUsage[user] = decayed
	}
}

// DecayFactorFor returns the multiplier that halves usage over halfLife when applied once per
// interval.
//
// Decay was previously a hardcoded 0.95 per minute, a half-life of about thirteen minutes. That
// is far too short to be fairshare: a user could saturate the cluster all morning and carry no
// penalty by lunchtime. A half-life measured in days is the norm.
func DecayFactorFor(interval, halfLife time.Duration) float64 {
	if halfLife <= 0 || interval <= 0 {
		return 1
	}
	return math.Pow(0.5, interval.Seconds()/halfLife.Seconds())
}

// QueuedJobs returns copies of every job currently waiting in the queue.
//
// Separate from ListJobs(StateQueued), which walks the whole job map: the queue slice holds
// exactly the queued jobs, so admission checks that run on every submit do not pay for a scan
// of everything the scheduler has ever seen.
func (gs *GlobalScheduler) QueuedJobs() []*Job {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	out := make([]*Job, 0, gs.queue.Len())
	for _, job := range gs.queue {
		out = append(out, job.Copy())
	}
	return out
}
