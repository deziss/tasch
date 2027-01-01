package jobindex

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
)

// Filter says which jobs to return. Empty fields do not narrow anything.
type Filter struct {
	// Visible reports whether the caller may see a job. It is required: without it a query fails and
	// a summary counts nothing, so that forgetting it cannot show everyone's jobs.
	Visible func(owner, account string) bool

	Since  time.Time // leaves out jobs that finished before
	States []string
	Search string // in the ID, command, user, node, partition or account; case is ignored

	User, Partition, Node, Array, Group string
	Accounts                            []string

	// Unix seconds.
	SubmittedAfter  int64 // inclusive
	SubmittedBefore int64 // exclusive
	FinishedAfter   int64 // inclusive; leaves out unfinished jobs
}

// Sort is the order of a list.
type Sort int

const (
	Newest Sort = iota
	Oldest
	Priority       // what the scheduler prefers first
	LongestRunning // by start time; only useful for running jobs
)

// Page says which part of a list to return, and how.
type Page struct {
	Sort     Sort
	Collapse bool // one row for each array or distributed job
	Size     int  // 0 for DefaultPageSize; at most MaxPageSize
	Token    string
	List     string // tells apart the tokens of different indexes; empty for the main one
}

const (
	DefaultPageSize = 100
	MaxPageSize     = 1000
)

// Counts counts jobs by state.
type Counts struct {
	Queued, Running, Completed, Failed, Cancelled int

	// Only set by Summary.
	FailedLastDay, WaitingOverHour int
}

func (c *Counts) add(state string) {
	switch state {
	case scheduler.StateQueued:
		c.Queued++
	case scheduler.StateRunning:
		c.Running++
	case scheduler.StateCompleted:
		c.Completed++
	case scheduler.StateFailed:
		c.Failed++
	case scheduler.StateCancelled:
		c.Cancelled++
	}
}

// Total is the number of jobs counted.
func (c *Counts) Total() int { return c.Queued + c.Running + c.Completed + c.Failed + c.Cancelled }

// Result is one row of a list.
type Result struct {
	Row
	// Tasks counts every task of a collapsed array or distributed job that the caller may see, also
	// those that do not match the filter. The row itself is its newest matching task.
	Tasks *Counts
}

var (
	// ErrBadToken reports a page token that is damaged or belongs to another query.
	ErrBadToken = errors.New("the page token does not belong to this query")

	errNoVisible = errors.New("jobindex: Filter.Visible is required")
)

// position is where a row stands in a list. Paging continues after the position of the last row, so
// rows that come and go elsewhere neither shift nor repeat the rest. In the order of Priority and
// LongestRunning, a job whose priority or start time changes between two pages does move.
type position struct {
	First  int64  `json:"f,omitempty"` // priority or start time
	Submit int64  `json:"s"`
	ID     string `json:"i"`
}

// order returns the comparison for a sort.
func (s Sort) order() func(a, b position) int {
	newest := func(a, b position) int {
		return cmp.Or(cmp.Compare(b.Submit, a.Submit), cmp.Compare(a.ID, b.ID))
	}
	switch s {
	case Newest:
		return newest
	case Oldest:
		return func(a, b position) int { return newest(b, a) }
	default:
		return func(a, b position) int {
			return cmp.Or(cmp.Compare(a.First, b.First), cmp.Compare(a.Submit, b.Submit), cmp.Compare(a.ID, b.ID))
		}
	}
}

// first is the part of a position that depends on the sort.
func (s Sort) first(e *entry) int64 {
	switch s {
	case Priority:
		return e.priority.Load()
	case LongestRunning:
		return unixNano(e.row.StartTime)
	default:
		return 0
	}
}

// found is a row that belongs in the list.
type found struct {
	at    position
	entry *entry
	tasks *Counts
}

// Query returns one page of the jobs that match, a token for the next page, which is empty after the
// last one, and the number of rows on all pages.
func (x *Index) Query(f Filter, p Page) (rows []Result, next string, total int, err error) {
	if f.Visible == nil {
		return nil, "", 0, errNoVisible
	}
	size := p.Size
	if size <= 0 {
		size = DefaultPageSize
	}
	size = min(size, MaxPageSize)
	query := fingerprint(&f, &p)
	after, err := decodeToken(p.Token, query)
	if err != nil {
		return nil, "", 0, err
	}

	top := &firstN{n: size + 1, order: p.Sort.order(), after: after}
	arrays := make(map[*group]*found)
	m := newMatcher(&f)
	visit := func(e *entry) bool {
		if !m.visible(e) {
			return true
		}
		if !p.Collapse || e.group == nil {
			if m.matches(e) {
				total++
				top.add(found{at: position{p.Sort.first(e), e.submit, e.row.ID}, entry: e})
			}
			return true
		}
		a := arrays[e.group]
		if a == nil {
			a = &found{tasks: &Counts{}}
			arrays[e.group] = a
		}
		a.tasks.add(e.row.State)
		if m.matches(e) {
			first := p.Sort.first(e)
			if a.entry == nil {
				a.at = position{first, e.group.newest.Load(), e.group.id}
			}
			a.at.First = min(a.at.First, first)
			if a.entry == nil || before(e, a.entry) {
				a.entry = e
			}
		}
		return true
	}
	// Starting at the end where the list starts, most rows arrive in order, which top is quick at.
	if snapshot := x.snapshot(); p.Sort == Newest {
		snapshot.Ascend(visit)
	} else {
		snapshot.Descend(visit)
	}
	for _, a := range arrays {
		if a.entry != nil {
			total++
			top.add(*a)
		}
	}

	page := top.result()
	if len(page) > size {
		page = page[:size]
		next = encodeToken(query, page[size-1].at)
	}
	for _, r := range page {
		row := r.entry.row
		row.Priority = int(r.entry.priority.Load())
		rows = append(rows, Result{Row: row, Tasks: r.tasks})
	}
	return rows, next, total, nil
}

// Summary counts the jobs that match.
func (x *Index) Summary(f Filter, now time.Time) Counts {
	var c Counts
	if f.Visible == nil {
		return c
	}
	m := newMatcher(&f)
	dayAgo, hourAgo := now.Add(-24*time.Hour).Unix(), now.Add(-time.Hour).UnixNano()
	x.snapshot().Ascend(func(e *entry) bool {
		if !m.visible(e) || !m.matches(e) {
			return true
		}
		c.add(e.row.State)
		if e.row.State == scheduler.StateFailed && e.finished >= dayAgo {
			c.FailedLastDay++
		}
		if e.row.State == scheduler.StateQueued && e.submit <= hourAgo {
			c.WaitingOverHour++
		}
		return true
	})
	return c
}

// matcher applies a filter to many rows.
type matcher struct {
	*Filter
	search string
	since  int64

	// Visible is asked once for each owner and account.
	known       map[[2]string]bool
	last        [2]string
	lastVisible bool
}

func newMatcher(f *Filter) *matcher {
	m := &matcher{Filter: f, search: strings.ToLower(strings.TrimSpace(f.Search)), known: make(map[[2]string]bool)}
	if !f.Since.IsZero() {
		m.since = f.Since.Unix()
	}
	return m
}

func (m *matcher) visible(e *entry) bool {
	if e.finished != 0 && e.finished < m.since {
		return false
	}
	who := [2]string{e.row.User, e.row.Account}
	if who == m.last && len(m.known) > 0 {
		return m.lastVisible
	}
	visible, ok := m.known[who]
	if !ok {
		visible = m.Visible(who[0], who[1])
		m.known[who] = visible
	}
	m.last, m.lastVisible = who, visible
	return visible
}

func (m *matcher) matches(e *entry) bool {
	r := &e.row
	switch {
	case len(m.States) > 0 && !slices.Contains(m.States, r.State),
		m.User != "" && r.User != m.User,
		len(m.Accounts) > 0 && !slices.Contains(m.Accounts, r.Account),
		m.Partition != "" && r.Partition != m.Partition,
		m.Array != "" && r.ArrayID != m.Array,
		m.Group != "" && r.GroupID != m.Group,
		m.Node != "" && !strings.EqualFold(r.WorkerNode, m.Node),
		m.SubmittedAfter != 0 && r.SubmitTime.Unix() < m.SubmittedAfter,
		m.SubmittedBefore != 0 && r.SubmitTime.Unix() >= m.SubmittedBefore,
		m.FinishedAfter != 0 && (e.finished == 0 || e.finished < m.FinishedAfter):
		return false
	}
	return m.search == "" || strings.Contains(e.text, m.search)
}

// firstN keeps the first n rows after a position, whatever order they come in.
type firstN struct {
	n     int
	order func(a, b position) int
	after *position
	rows  []found
	limit *position // rows from here on are not among the first n
}

func (t *firstN) add(r found) {
	if t.after != nil && t.order(r.at, *t.after) <= 0 || t.limit != nil && t.order(r.at, *t.limit) >= 0 {
		return
	}
	if t.rows = append(t.rows, r); len(t.rows) >= 2*t.n {
		t.trim()
	}
}

func (t *firstN) trim() {
	slices.SortFunc(t.rows, func(a, b found) int { return t.order(a.at, b.at) })
	if len(t.rows) >= t.n {
		t.rows = t.rows[:t.n]
		limit := t.rows[t.n-1].at
		t.limit = &limit
	}
}

func (t *firstN) result() []found {
	t.trim()
	return t.rows
}

// token is a position together with the query it belongs to.
type token struct {
	Query uint64   `json:"q"`
	After position `json:"a"`
}

// fingerprint identifies a query. Since moves with the clock and the page size may change, so they
// are not part of it.
func fingerprint(f *Filter, p *Page) uint64 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%q %d %t %q %q %q %q %q %q %q %q %d %d %d", p.List, p.Sort, p.Collapse, f.States, f.Search, f.User,
		f.Partition, f.Node, f.Array, f.Group, f.Accounts, f.SubmittedAfter, f.SubmittedBefore, f.FinishedAfter)
	return h.Sum64()
}

func encodeToken(query uint64, after position) string {
	data, _ := json.Marshal(token{Query: query, After: after}) // cannot fail for these types
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeToken(s string, query uint64) (*position, error) {
	if s == "" {
		return nil, nil
	}
	var t token
	data, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || json.Unmarshal(data, &t) != nil || t.Query != query {
		return nil, ErrBadToken
	}
	return &t.After, nil
}
