package jobindex

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/deziss/tasch/pkg/scheduler"
)

var t0 = time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)

func everyone(string, string) bool { return true }

func job(id, state string, submitted time.Duration, change ...func(*scheduler.Job)) *scheduler.Job {
	j := &scheduler.Job{ID: id, State: state, SubmitTime: t0.Add(submitted), User: "alice", Command: "run " + id}
	if state != scheduler.StateQueued {
		j.StartTime = j.SubmitTime.Add(time.Second)
	}
	if scheduler.IsTerminal(state) {
		j.EndTime = j.SubmitTime.Add(time.Minute)
	}
	for _, c := range change {
		c(j)
	}
	return j
}

func indexOf(jobs ...*scheduler.Job) *Index {
	x := New()
	for _, j := range jobs {
		x.Put(j)
	}
	return x
}

func query(t *testing.T, x *Index, f Filter, p Page) (ids []string, next string, total int) {
	t.Helper()
	if f.Visible == nil {
		f.Visible = everyone
	}
	rows, next, total, err := x.Query(f, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	return ids, next, total
}

func wantIDs(t *testing.T, x *Index, f Filter, p Page, want ...string) {
	t.Helper()
	got, next, total := query(t, x, f, p)
	if !slices.Equal(got, want) || total != len(want) || next != "" {
		t.Errorf("got %v (total %d, next %q), want %v", got, total, next, want)
	}
}

func TestEveryFilter(t *testing.T) {
	x := indexOf(
		job("a", "QUEUED", 1*time.Hour, func(j *scheduler.Job) { j.Account, j.Partition = "vision", "gpu" }),
		job("b", "RUNNING", 2*time.Hour, func(j *scheduler.Job) { j.WorkerNode, j.Account = "Node-7", "speech" }),
		job("c", "FAILED", 3*time.Hour, func(j *scheduler.Job) { j.User, j.Command = "Bob", "python Train.py" }),
		job("d", "COMPLETED", 4*time.Hour, func(j *scheduler.Job) { j.ArrayID = "arr" }),
		job("e", "CANCELLED", 5*time.Hour, func(j *scheduler.Job) { j.GroupID = "dj-1" }),
	)
	at := func(d time.Duration) int64 { return t0.Add(d).Unix() }
	for name, tc := range map[string]struct {
		f    Filter
		want []string
	}{
		"nothing":            {Filter{}, []string{"e", "d", "c", "b", "a"}},
		"states":             {Filter{States: []string{"QUEUED", "FAILED"}}, []string{"c", "a"}},
		"no such state":      {Filter{States: []string{"ODD"}}, nil},
		"user":               {Filter{User: "Bob"}, []string{"c"}},
		"accounts":           {Filter{Accounts: []string{"vision", "speech"}}, []string{"b", "a"}},
		"partition":          {Filter{Partition: "gpu"}, []string{"a"}},
		"node, any case":     {Filter{Node: "node-7"}, []string{"b"}},
		"array":              {Filter{Array: "arr"}, []string{"d"}},
		"group":              {Filter{Group: "dj-1"}, []string{"e"}},
		"submitted after":    {Filter{SubmittedAfter: at(4 * time.Hour)}, []string{"e", "d"}},
		"submitted before":   {Filter{SubmittedBefore: at(2 * time.Hour)}, []string{"a"}},
		"finished after":     {Filter{FinishedAfter: at(4*time.Hour + time.Minute)}, []string{"e", "d"}},
		"since":              {Filter{Since: t0.Add(4 * time.Hour)}, []string{"e", "d", "b", "a"}},
		"search ID":          {Filter{Search: "RUN A"}, []string{"a"}},
		"search command":     {Filter{Search: "train.PY"}, []string{"c"}},
		"search user":        {Filter{Search: "bob"}, []string{"c"}},
		"search node":        {Filter{Search: "node-"}, []string{"b"}},
		"search partition":   {Filter{Search: "gpu"}, []string{"a"}},
		"search account":     {Filter{Search: "visi"}, []string{"a"}},
		"search across":      {Filter{Search: "bobgpu"}, nil},
		"filters all apply":  {Filter{States: []string{"QUEUED"}, User: "Bob"}, nil},
		"search with spaces": {Filter{Search: "  train "}, []string{"c"}},
	} {
		t.Run(name, func(t *testing.T) { wantIDs(t, x, tc.f, Page{}, tc.want...) })
	}
}

func TestSorts(t *testing.T) {
	prio := func(p int) func(*scheduler.Job) { return func(j *scheduler.Job) { j.Priority = p } }
	started := func(d time.Duration) func(*scheduler.Job) {
		return func(j *scheduler.Job) { j.StartTime = t0.Add(d) }
	}
	x := indexOf(
		job("a", "QUEUED", 1*time.Hour, prio(5)), job("b", "QUEUED", 2*time.Hour, prio(1)),
		job("c", "QUEUED", 3*time.Hour, prio(5)), job("a2", "QUEUED", 1*time.Hour, prio(5)),
		job("r1", "RUNNING", 4*time.Hour, started(9*time.Hour), prio(9)),
		job("r2", "RUNNING", 5*time.Hour, started(6*time.Hour), prio(9)),
	)
	queued, running := Filter{States: []string{"QUEUED"}}, Filter{States: []string{"RUNNING"}}
	wantIDs(t, x, queued, Page{Sort: Newest}, "c", "b", "a", "a2")
	wantIDs(t, x, queued, Page{Sort: Oldest}, "a2", "a", "b", "c")
	wantIDs(t, x, queued, Page{Sort: Priority}, "b", "a", "a2", "c")
	wantIDs(t, x, running, Page{Sort: LongestRunning}, "r2", "r1")

	x.SetPriority("c", 0)
	x.SetPriority("unknown", 0)
	wantIDs(t, x, queued, Page{Sort: Priority}, "c", "b", "a", "a2")
}

// Walking the pages must give every row once, for every sort, collapsed or not.
func TestPagesGiveEveryRowOnce(t *testing.T) {
	x := New()
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 500 {
		x.Put(job(fmt.Sprintf("j%03d", r.IntN(1000)*1000+i), "RUNNING", time.Duration(r.IntN(40))*time.Second, func(j *scheduler.Job) {
			j.Priority, j.StartTime = r.IntN(4), t0.Add(time.Duration(r.IntN(30))*time.Second)
			if i%3 == 0 {
				j.ArrayID = fmt.Sprintf("arr%d", i%21)
			}
		}))
	}
	for _, sort := range []Sort{Newest, Oldest, Priority, LongestRunning} {
		for _, collapse := range []bool{false, true} {
			all, _, total := query(t, x, Filter{}, Page{Sort: sort, Collapse: collapse, Size: 1000})
			if len(all) != total || (!collapse && total != 500) {
				t.Fatalf("sort %d: %d rows, total %d", sort, len(all), total)
			}
			var walked []string
			for p := (Page{Sort: sort, Collapse: collapse, Size: 7}); ; {
				ids, next, n := query(t, x, Filter{}, p)
				if n != total {
					t.Fatalf("total changed from %d to %d", total, n)
				}
				walked = append(walked, ids...)
				if p.Token = next; next == "" {
					break
				}
			}
			if !slices.Equal(walked, all) {
				t.Errorf("sort %d, collapse %v: pages gave %d rows in another order than one page of %d", sort, collapse, len(walked), len(all))
			}
		}
	}
}

// Jobs arrive, finish and are pruned between two pages. Those that stay must all appear, once.
func TestPagingWhileJobsChange(t *testing.T) {
	for _, collapse := range []bool{false, true} {
		x := New()
		stays := map[string]bool{}
		for i := range 300 {
			id := fmt.Sprintf("j%03d", i)
			j := job(id, "RUNNING", time.Duration(i)*time.Second)
			if i%10 >= 7 { // three tasks of one array, submitted one after another
				j.ArrayID = fmt.Sprintf("arr%02d", i/10)
				id = j.ArrayID
			}
			x.Put(j)
			stays[id] = true
			if !collapse {
				stays[j.ID] = true
				delete(stays, j.ArrayID)
			}
		}
		seen := map[string]int{}
		r := rand.New(rand.NewPCG(3, 4))
		gone := map[string]bool{}
		p := Page{Collapse: collapse, Size: 11}
		for round := 0; ; round++ {
			rows, next, _, err := x.Query(Filter{Visible: everyone}, p)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				id := row.ID
				if collapse && row.ArrayID != "" {
					id = row.ArrayID
				}
				seen[id]++
			}
			if p.Token = next; next == "" {
				break
			}
			x.Put(job(fmt.Sprintf("new%d", round), "QUEUED", time.Hour+time.Duration(round)*time.Second))
			for range 20 { // some finish, and some of those are pruned
				i := r.IntN(300)
				j := job(fmt.Sprintf("j%03d", i), "COMPLETED", time.Duration(i)*time.Second)
				if i%10 >= 7 {
					j.ArrayID = fmt.Sprintf("arr%02d", i/10)
				}
				if i%10 == 9 || i%10 == 1 { // the newest task of an array, or a single job
					j.EndTime = t0.Add(-time.Hour)
					gone[j.ID] = true
				}
				x.Put(j)
			}
			// The last row of the page, which the token points at, goes too. A plain job only.
			if last := rows[len(rows)-1]; last.ArrayID == "" {
				j := job(last.ID, "FAILED", last.SubmitTime.Sub(t0), func(j *scheduler.Job) { j.EndTime = t0.Add(-time.Hour) })
				x.Put(j)
				gone[last.ID] = true
			}
			x.Prune(t0)
		}
		for id := range stays {
			if n := seen[id]; n > 1 || (n == 0 && !gone[id]) {
				t.Errorf("collapse %v: %s was listed %d times", collapse, id, n)
			}
		}
	}
}

func TestATokenFromAnotherQueryIsRefused(t *testing.T) {
	x := indexOf(job("a", "QUEUED", 0), job("b", "QUEUED", 1), job("c", "QUEUED", 2))
	f := Filter{Visible: everyone, States: []string{"QUEUED"}}
	_, token, _ := query(t, x, f, Page{Size: 1})
	if token == "" {
		t.Fatal("no token")
	}
	// The page size is not part of the query.
	if ids, _, _ := query(t, x, f, Page{Size: 2, Token: token}); !slices.Equal(ids, []string{"b", "a"}) {
		t.Errorf("second page: %v", ids)
	}
	other := f
	other.Search = "run"
	swapped := Filter{Visible: everyone, User: "x"}
	_, userToken, _ := query(t, indexOf(job("a", "QUEUED", 0, func(j *scheduler.Job) { j.User = "x" }),
		job("b", "QUEUED", 1, func(j *scheduler.Job) { j.User = "x" })), swapped, Page{Size: 1})
	for name, tc := range map[string]struct {
		f Filter
		p Page
	}{
		"other filter":            {other, Page{Token: token}},
		"other sort":              {f, Page{Token: token, Sort: Oldest}},
		"collapse":                {f, Page{Token: token, Collapse: true}},
		"offset":                  {f, Page{Token: "100"}},
		"garbage":                 {f, Page{Token: "not-a-token"}},
		"same value, other field": {Filter{Visible: everyone, Partition: "x"}, Page{Token: userToken}},
	} {
		if _, _, _, err := x.Query(tc.f, tc.p); !errors.Is(err, ErrBadToken) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCollapse(t *testing.T) {
	arr := func(i int) func(*scheduler.Job) {
		return func(j *scheduler.Job) { j.ArrayID, j.ArrayIndex = "arr", i }
	}
	x := indexOf(
		job("t1", "COMPLETED", 1*time.Second, arr(1)), job("t2", "FAILED", 2*time.Second, arr(2)),
		job("t3", "RUNNING", 3*time.Second, arr(3)), job("t4", "QUEUED", 4*time.Second, arr(4)),
		job("g1", "RUNNING", 5*time.Second, func(j *scheduler.Job) { j.GroupID = "dj" }),
		job("g2", "CANCELLED", 5*time.Second, func(j *scheduler.Job) { j.GroupID = "dj" }),
		job("single", "QUEUED", 6*time.Second),
	)
	wantIDs(t, x, Filter{}, Page{Collapse: true}, "single", "g1", "t4")

	for _, sort := range []Sort{Newest, Oldest} {
		rows, _, total, err := x.Query(Filter{Visible: everyone, States: []string{"COMPLETED", "FAILED"}}, Page{Collapse: true, Sort: sort})
		if err != nil || total != 1 || len(rows) != 1 {
			t.Fatalf("%v, %d rows, total %d", err, len(rows), total)
		}
		// The newest task that matches, and the counts of all of them.
		if r := rows[0]; r.ID != "t2" || r.Tasks == nil || *r.Tasks != (Counts{Queued: 1, Running: 1, Completed: 1, Failed: 1}) {
			t.Errorf("sort %d: %s with %+v", sort, r.ID, r.Tasks)
		}
	}
	rows, _, _, _ := x.Query(Filter{Visible: everyone, States: []string{"QUEUED"}, Search: "single"}, Page{Collapse: true})
	if len(rows) != 1 || rows[0].Tasks != nil {
		t.Errorf("a job on its own has task counts: %+v", rows)
	}
}

// Nothing may hint at a job the caller must not see: not the totals, not the counts, not a search.
func TestHiddenJobsLeaveNoTrace(t *testing.T) {
	x := indexOf(
		job("mine", "QUEUED", 1*time.Second, func(j *scheduler.Job) { j.ArrayID = "arr" }),
		job("theirs", "FAILED", 2*time.Second, func(j *scheduler.Job) {
			j.ArrayID, j.User, j.Account, j.Command = "arr", "bob", "secret", "merger.sh"
		}),
	)
	mine := func(owner, _ string) bool { return owner == "alice" }
	rows, next, total, err := x.Query(Filter{Visible: mine}, Page{Collapse: true})
	if err != nil || total != 1 || next != "" || len(rows) != 1 || *rows[0].Tasks != (Counts{Queued: 1}) {
		t.Errorf("%v: total %d, rows %+v", err, total, rows)
	}
	for _, f := range []Filter{{Search: "merger"}, {User: "bob"}, {Accounts: []string{"secret"}}, {States: []string{"FAILED"}}, {Array: "arr", Search: "theirs"}} {
		f.Visible = mine
		wantIDs(t, x, f, Page{})
		if c := x.Summary(f, t0); c != (Counts{}) {
			t.Errorf("%+v counts %+v", f, c)
		}
	}
	// Forgetting to say who is asking must not mean everyone.
	if rows, _, total, err := x.Query(Filter{}, Page{}); err == nil || total != 0 || rows != nil {
		t.Errorf("a query without Visible gave %d rows", total)
	}
	if c := x.Summary(Filter{}, t0); c != (Counts{}) {
		t.Errorf("a summary without Visible gave %+v", c)
	}
}

func TestVisibleSeesTheAccount(t *testing.T) {
	x := indexOf(job("a", "QUEUED", 0, func(j *scheduler.Job) { j.Account = "vision" }), job("b", "QUEUED", 1))
	wantIDs(t, x, Filter{Visible: func(_, account string) bool { return account == "vision" }}, Page{}, "a")
}

func TestSummary(t *testing.T) {
	now := t0.Add(48 * time.Hour)
	x := indexOf(
		job("q1", "QUEUED", 47*time.Hour), job("q2", "QUEUED", 47*time.Hour+time.Second), job("r", "RUNNING", 0),
		job("c", "COMPLETED", 0), job("x", "CANCELLED", 0),
		job("f1", "FAILED", 24*time.Hour), job("f2", "FAILED", 23*time.Hour), job("f3", "FAILED", 0),
	)
	got := x.Summary(Filter{Visible: everyone, Since: t0.Add(time.Hour)}, now)
	want := Counts{Queued: 2, Running: 1, Failed: 2, FailedLastDay: 1, WaitingOverHour: 1}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestAChangeReplacesTheRow(t *testing.T) {
	x := indexOf(job("a", "QUEUED", 0), job("b", "QUEUED", 1))
	x.Put(job("a", "RUNNING", 5*time.Second, func(j *scheduler.Job) { j.WorkerNode = "n1" })) // also another submit time
	wantIDs(t, x, Filter{}, Page{}, "a", "b")
	wantIDs(t, x, Filter{Search: "n1"}, Page{}, "a")
	wantIDs(t, x, Filter{States: []string{"QUEUED"}}, Page{}, "b")
}

func TestPrune(t *testing.T) {
	x := indexOf(job("old", "FAILED", 0), job("new", "COMPLETED", time.Hour), job("waiting", "QUEUED", 0),
		job("odd", "FAILED", 0, func(j *scheduler.Job) { j.EndTime = time.Time{} }))
	if n := x.Prune(t0.Add(time.Hour)); n != 2 {
		t.Errorf("pruned %d", n)
	}
	wantIDs(t, x, Filter{}, Page{}, "new", "waiting")
}

func TestReset(t *testing.T) {
	x := indexOf(job("gone", "RUNNING", 0), job("done", "FAILED", 1), job("kept", "QUEUED", 2))
	x.Reset([]*scheduler.Job{job("kept", "RUNNING", 2), job("new", "QUEUED", 3)})
	wantIDs(t, x, Filter{}, Page{}, "new", "kept", "done")
	wantIDs(t, x, Filter{States: []string{"RUNNING"}}, Page{}, "kept")
}

func TestLongTextIsCutAtACharacter(t *testing.T) {
	r := RowOf(job("a", "QUEUED", 0, func(j *scheduler.Job) { j.Command = "x" + strings.Repeat("é", 4000) }))
	if len(r.Command) > 1024 || len(r.Command) < 1020 || !utf8.ValidString(r.Command) {
		t.Errorf("%d bytes, valid: %v", len(r.Command), utf8.ValidString(r.Command))
	}
}

func TestReadersAndWritersTogether(t *testing.T) {
	x := New()
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range 500 {
				id := fmt.Sprintf("%d-%d", w, i)
				array := func(j *scheduler.Job) { j.ArrayID = fmt.Sprint("arr", i%5) }
				x.Put(job(id, "QUEUED", time.Duration(i), array))
				x.SetPriority(id, i)
				x.Put(job(id, "FAILED", time.Duration(i), array))
			}
		})
		wg.Go(func() {
			for range 50 {
				if _, _, _, err := x.Query(Filter{Visible: everyone}, Page{Sort: Priority, Collapse: w%2 == 0, Size: 10}); err != nil {
					t.Error(err)
				}
				x.Summary(Filter{Visible: everyone}, t0)
				x.Prune(t0)
			}
		})
	}
	wg.Wait()
	if _, _, n := query(t, x, Filter{}, Page{}); n != 2000 {
		t.Errorf("%d rows", n)
	}
	x.Prune(t0.Add(time.Hour))
	if len(x.groups) != 0 || x.rows.Len() != 0 {
		t.Errorf("%d groups and %d rows are left", len(x.groups), x.rows.Len())
	}
}
