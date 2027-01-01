package daemon

import (
	"testing"

	pb "github.com/deziss/tasch/api/v1"
)

func TestEveryArrayTaskKnowsTheSpecification(t *testing.T) {
	m := newTestMaster(t)
	m.submit(t, adminCtx(), &pb.SubmitJobRequest{CelRequirement: "true", Command: "x", Array: "1-3%2"})
	jobs := m.queue.QueuedJobs()
	if len(jobs) != 3 {
		t.Fatalf("%d tasks, want 3", len(jobs))
	}
	for _, job := range jobs {
		if job.ArraySpec != "1-3%2" {
			t.Errorf("task %d has specification %q", job.ArrayIndex, job.ArraySpec)
		}
	}
}
