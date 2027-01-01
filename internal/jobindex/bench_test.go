package jobindex

import (
	"fmt"
	"testing"
	"time"

	"github.com/deziss/tasch/pkg/scheduler"
)

// benchIndex has the size the console must stay quick at: 100,000 waiting jobs and as many finished.
func benchIndex() *Index {
	x := New()
	for i := range 200_000 {
		state := scheduler.StateQueued
		if i%2 == 1 {
			state = []string{"COMPLETED", "FAILED", "CANCELLED"}[i%3]
		}
		x.Put(job(fmt.Sprintf("%016x", uint64(i)*0x9E3779B97F4A7C15), state, time.Duration(i)*time.Millisecond, func(j *scheduler.Job) {
			j.Command = fmt.Sprintf("python train.py --config configs/model-%d.yaml --epochs 100 --learning-rate 0.0003", i)
			j.User, j.Account = fmt.Sprintf("user%d", i%200), fmt.Sprintf("team%d", i%20)
			j.WorkerNode, j.Priority = fmt.Sprintf("node-%03d", i%500), 100+i%7
			if i%10 < 5 {
				j.ArrayID = fmt.Sprintf("arr-%d", i/1000)
			}
		}))
	}
	return x
}

func BenchmarkQuery(b *testing.B) {
	x := benchIndex()
	own := func(owner, account string) bool { return owner == "user7" || account == "team3" }
	for _, bc := range []struct {
		name string
		f    Filter
		p    Page
	}{
		{"all", Filter{}, Page{}},
		{"state", Filter{States: []string{"FAILED"}}, Page{}},
		{"search", Filter{Search: "model-199999"}, Page{}},
		{"search-common", Filter{Search: "train"}, Page{}},
		{"search-of-one-user", Filter{Search: "model-7", Visible: own}, Page{}},
		{"oldest", Filter{}, Page{Sort: Oldest}},
		{"priority", Filter{States: []string{"QUEUED"}}, Page{Sort: Priority, Size: 1000}},
		{"collapse", Filter{}, Page{Collapse: true}},
	} {
		if bc.f.Visible == nil {
			bc.f.Visible = everyone
		}
		b.Run(bc.name, func(b *testing.B) {
			for b.Loop() {
				if _, _, _, err := x.Query(bc.f, bc.p); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("summary", func(b *testing.B) {
		for b.Loop() {
			x.Summary(Filter{Visible: everyone}, t0)
		}
	})
}

// Put runs under the scheduler's lock. Lists taken in between make it copy parts of the tree.
func BenchmarkPut(b *testing.B) {
	x := benchIndex()
	var jobs []*scheduler.Job
	for i := range 1000 {
		jobs = append(jobs, job(fmt.Sprintf("%016x", uint64(i*200)*0x9E3779B97F4A7C15), "RUNNING", time.Duration(i*200)*time.Millisecond))
	}
	for _, snapshots := range []bool{false, true} {
		b.Run(fmt.Sprintf("snapshots=%v", snapshots), func(b *testing.B) {
			i := 0
			for b.Loop() {
				if snapshots && i%10 == 0 {
					x.snapshot()
				}
				x.Put(jobs[i%len(jobs)])
				i++
			}
		})
	}
}
