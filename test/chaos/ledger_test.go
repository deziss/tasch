//go:build chaos

package chaos

import (
	"context"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The rules. Each is counted under its name, and a test fails if any count is above zero.
const (
	ruleSubmitLost    = "a confirmed submission is gone after a restart"
	ruleIllegalState  = "a job is in a state nothing explains"
	ruleCancelUndone  = "a confirmed cancel or final state changed"
	rulePartialArray  = "an array is saved in part"
	rulePartialGang   = "a gang is saved in part, or without its group"
	ruleFalseConfirm  = "something was confirmed while no save could succeed"
	ruleResultLost    = "a result the worker was told is recorded is gone"
	ruleTerminal      = "a finished job changed its state"
	ruleAttemptTwice  = "an attempt number was used twice"
	ruleRetryLost     = "a waiting retry did not happen"
	ruleRetryRevived  = "a job was retried after its cancel was confirmed"
	ruleDependantRan  = "a job ran although what it depends on failed"
	ruleDependantLost = "a job failed or did not run although what it depends on allows it"
	ruleDependantHang = "a job whose dependency failed waits for ever"
	ruleReadiness     = "the master reports itself ready while it cannot save"
	ruleNoRecovery    = "the master does not recover once saves work again"
	ruleExit          = "the master exited by itself"
)

// ledger records what clients were told and checks it against the cluster.
type ledger struct {
	c *cluster

	mu         sync.Mutex
	subs       []*submission
	finals     map[string]string // job ID -> final state a client was told
	cancels    map[string]bool   // jobs somebody tried to cancel, whatever the answer was
	unknown    int               // submissions that ended in an error
	violations map[string][]string
}

// submission is one confirmed submit: a job, an array or a gang.
type submission struct {
	kind      string
	ids       []string
	startedAt time.Time // before the request was sent
	gone      bool      // already reported
}

func newLedger(c *cluster) *ledger {
	return &ledger{c: c, finals: map[string]string{}, cancels: map[string]bool{}, violations: map[string][]string{}}
}

func (l *ledger) violate(rule, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.violateLocked(rule, format, args...)
}

func (l *ledger) violateLocked(rule, format string, args ...any) {
	l.violations[rule] = append(l.violations[rule], fmt.Sprintf(format, args...))
}

// errors returns how many submissions ended in an error.
func (l *ledger) errors() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.unknown
}

// report fails the test for every broken rule and logs the totals either way.
func (l *ledger) report() {
	l.c.t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	kinds := map[string]int{}
	for _, s := range l.subs {
		kinds[s.kind]++
	}
	l.c.t.Logf("confirmed submissions %v, unknown outcomes %d, confirmed final states %d, results acknowledged %d, executions %d",
		kinds, l.unknown, len(l.finals), len(l.c.proxy.recordedAcks()), len(l.c.executions()))
	for _, rule := range slices.Sorted(maps.Keys(l.violations)) {
		cases := l.violations[rule]
		shown := cases[:min(len(cases), 5)]
		l.c.t.Errorf("%d x %s\n  %s", len(cases), rule, strings.Join(shown, "\n  "))
	}
}

// --- load ---

// load submits and cancels from several clients at once until the returned function is called.
func (l *ledger) load(rng *rand.Rand, clients int) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range clients {
		client := rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64()))
		wg.Go(func() {
			for ctx.Err() == nil {
				if l.submitRandom(client) {
					pause(ctx, 2*time.Millisecond)
				} else {
					pause(ctx, 20*time.Millisecond)
				}
			}
		})
	}
	canceller := rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64()))
	wg.Go(func() {
		for ctx.Err() == nil {
			l.cancelRandom(canceller)
			pause(ctx, 15*time.Millisecond)
		}
	})
	return func() { cancel(); wg.Wait() }
}

// loadTimeout bounds one request under load. A master that cannot save may let requests wait.
const loadTimeout = 5 * time.Second

// submitRandom submits a single job, an array or a gang, and reports whether it was confirmed.
func (l *ledger) submitRandom(rng *rand.Rand) bool {
	ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
	defer cancel()

	sub := &submission{startedAt: time.Now()}
	var err error
	switch n := rng.IntN(100); {
	case n < 80:
		sub.kind = "single"
		var resp *pb.SubmitJobResponse
		if resp, err = l.c.client.SubmitJob(ctx, &pb.SubmitJobRequest{
			CelRequirement: "true", Command: "true", User: "chaos"}); err == nil {
			sub.ids = []string{resp.JobId}
		}
	case n < 92:
		sub.kind = "array"
		size := 2 + rng.IntN(19)
		var resp *pb.SubmitJobResponse
		if resp, err = l.c.client.SubmitJob(ctx, &pb.SubmitJobRequest{
			CelRequirement: "true", Command: "true", User: "chaos", Array: fmt.Sprintf("1-%d", size)}); err == nil {
			sub.ids = resp.JobIds
			if len(sub.ids) != size {
				l.violate(rulePartialArray, "array of %d confirmed with %d jobs", size, len(sub.ids))
			}
		}
	default:
		sub.kind = "gang"
		var resp *pb.SubmitDistributedJobResponse
		if resp, err = l.c.client.SubmitDistributedJob(ctx, &pb.SubmitDistributedJobRequest{
			CelRequirement: "true", Command: "true", User: "chaos", NumNodes: int32(1 + rng.IntN(3))}); err == nil {
			sub.ids = resp.JobIds
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		l.unknown++
		switch status.Code(err) {
		case codes.InvalidArgument, codes.Unimplemented, codes.PermissionDenied, codes.Unauthenticated:
			l.c.t.Errorf("harness: the load sends requests the master refuses: %v", err)
		}
		return false
	}
	l.subs = append(l.subs, sub)
	return true
}

// cancelRandom cancels a confirmed job, sometimes twice: "already cancelled" is a promise too.
func (l *ledger) cancelRandom(rng *rand.Rand) {
	l.mu.Lock()
	if len(l.subs) == 0 {
		l.mu.Unlock()
		return
	}
	// Mostly recent jobs: those are the ones whose submission may not be saved yet.
	recent := l.subs[max(0, len(l.subs)-50):]
	sub := recent[rng.IntN(len(recent))]
	id, gone := sub.ids[rng.IntN(len(sub.ids))], sub.gone
	l.mu.Unlock()
	if gone {
		return
	}
	for range 1 + rng.IntN(2) {
		if state, ok := l.cancel(id); ok {
			l.confirmFinal(id, state)
		}
	}
}

// cancel returns the final state the master claims the job has now, if it made such a claim.
func (l *ledger) cancel(id string) (state string, confirmed bool) {
	l.mu.Lock()
	l.cancels[id] = true
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
	defer cancel()
	resp, err := l.c.client.CancelJob(ctx, &pb.CancelJobRequest{JobId: id})
	if err != nil || !isFinal(resp.Status) {
		return "", false
	}
	return resp.Status, true
}

func (l *ledger) confirmFinal(id, state string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if before, known := l.finals[id]; known && before != state {
		l.violateLocked(ruleCancelUndone, "job %s: a client was told %s, and later %s", id, before, state)
		return
	}
	l.finals[id] = state
}

func isFinal(state string) bool {
	return state == "COMPLETED" || state == "FAILED" || state == "CANCELLED"
}

// --- checks ---

// mark returns the position to give to check for "everything confirmed from here on".
func (l *ledger) mark() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.subs)
}

// check compares what clients were told with a running master, from a mark on. It must be called
// while no load runs. It returns how many submissions are gone.
func (l *ledger) check(from int) int {
	l.c.t.Helper()
	gone := 0
	for _, sub := range l.subs[from:] {
		if sub.gone {
			continue
		}
		var missing []string
		for _, id := range sub.ids {
			state := l.c.state(id)
			want, final := l.finals[id]
			switch {
			case state == "NOT_FOUND":
				missing = append(missing, id)
			case final && state != want:
				l.violate(ruleCancelUndone, "job %s: a client was told %s, after the restart it is %s", id, want, state)
				delete(l.finals, id) // once is enough
			case !final && !legal(state, sub.kind == "gang" || l.cancels[id]):
				l.violate(ruleIllegalState, "%s job %s is %q", sub.kind, id, state)
			}
		}
		if len(missing) > 0 {
			sub.gone = true
			gone++
			l.violate(ruleSubmitLost, "%s: %d of its %d jobs, such as %s", sub.kind, len(missing), len(sub.ids), missing[0])
		}
	}
	return gone
}

// legal says which states a confirmed job may have when no client was told a final one. Every
// command of the load succeeds, but a job can fail because a kill cut its dispatch short. A job can
// be cancelled by a request that got no answer, and a gang is cancelled as a whole when it cannot
// continue.
func legal(state string, mayBeCancelled bool) bool {
	switch state {
	case "QUEUED", "RUNNING", "COMPLETED", "FAILED":
		return true
	case "CANCELLED":
		return mayBeCancelled
	}
	return false
}

// checkSaved reads the database a killed master left behind. Every array and gang in it must be
// complete, also those whose submission ended in an error.
func (l *ledger) checkSaved() {
	l.c.t.Helper()
	// A copy, because opening a database writes to it.
	copied := filepath.Join(l.c.dir, "inspect.db")
	if err := copyFile(copied, filepath.Join(l.c.masterData, "tasch.db")); err != nil {
		l.c.t.Fatalf("harness: %v", err)
	}
	db, err := store.Open(copied)
	if err != nil {
		l.c.t.Errorf("the database a killed master left behind cannot be opened: %v", err)
		return
	}
	defer func() { _ = db.Close() }()
	jobs, err := db.LoadJobs()
	if err != nil {
		l.c.t.Fatalf("reading saved jobs: %v", err)
	}
	groups, err := db.LoadGroups()
	if err != nil {
		l.c.t.Fatalf("reading saved groups: %v", err)
	}

	type unit struct{ have, want int }
	arrays, gangs := map[string]unit{}, map[string]unit{}
	for _, job := range jobs {
		if job.ArrayID != "" {
			want, _ := strconv.Atoi(job.EnvVars["TASCH_ARRAY_TASK_COUNT"])
			arrays[job.ArrayID] = unit{arrays[job.ArrayID].have + 1, want}
		}
		if job.GroupID != "" {
			want, _ := strconv.Atoi(job.EnvVars["WORLD_SIZE"])
			gangs[job.GroupID] = unit{gangs[job.GroupID].have + 1, want}
		}
	}
	for id, u := range arrays {
		if u.have != u.want {
			l.violateOnce(rulePartialArray, id, "%d of %d jobs", u.have, u.want)
		}
	}
	grouped := map[string]bool{}
	for _, g := range groups {
		grouped[g.GroupID] = true
		if have := gangs[g.GroupID].have; have != g.NumNodes {
			l.violateOnce(rulePartialGang, g.GroupID, "the group and %d of its %d ranks", have, g.NumNodes)
		}
	}
	for id, u := range gangs {
		if !grouped[id] {
			l.violateOnce(rulePartialGang, id, "%d of %d ranks and no group", u.have, u.want)
		}
	}
}

// violateOnce counts an array or gang only the first time it is found broken.
func (l *ledger) violateOnce(rule, id, format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !slices.ContainsFunc(l.violations[rule], func(v string) bool { return strings.HasPrefix(v, id+": ") }) {
		l.violateLocked(rule, id+": "+format, args...)
	}
}

// checkResults compares the results the worker was told are recorded with a running master, and
// looks for attempt numbers that were used twice. seen remembers what was already reported.
func (l *ledger) checkResults(seen map[attemptKey]bool) {
	l.c.t.Helper()
	latest := map[string]ack{}
	for _, a := range l.c.proxy.recordedAcks() {
		if old, ok := latest[a.job]; !ok || a.attempt >= old.attempt {
			latest[a.job] = a
		}
	}
	for _, a := range latest {
		want := "FAILED"
		if a.success {
			want = "COMPLETED"
		}
		if seen[a.attemptKey] {
			continue
		}
		l.mu.Lock()
		cancelled := l.cancels[a.job]
		l.mu.Unlock()
		// The result of a job that was cancelled first is accepted and ignored.
		if state := l.c.state(a.job); state != want && !(cancelled && state == "CANCELLED") {
			seen[a.attemptKey] = true
			l.violate(ruleResultLost, "job %s attempt %d: recorded as %s, now %s", a.job, a.attempt, want, state)
		}
	}
}

// checkAttempts looks for attempt numbers that were sent out or executed more than once.
func (l *ledger) checkAttempts() {
	l.c.proxy.mu.Lock()
	for key, n := range l.c.proxy.dispatches {
		if n > 1 {
			l.violate(ruleAttemptTwice, "job %s attempt %d was dispatched %d times", key.job, key.attempt, n)
		}
	}
	l.c.proxy.mu.Unlock()
	runs := map[execution]int{}
	for _, e := range l.c.executions() {
		runs[e]++
	}
	for e, n := range runs {
		if n > 1 {
			l.violate(ruleAttemptTwice, "job %s attempt %s was executed %d times", e.job, e.attempt, n)
		}
	}
}

func copyFile(to, from string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}

// observe asks for a job's state while the master may be dying. ok is false without an answer.
func (l *ledger) observe(id string) (state string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	resp, err := l.c.client.GetJobStatus(ctx, &pb.GetJobStatusRequest{JobId: id})
	if err != nil {
		return "", false
	}
	return resp.State, true
}
