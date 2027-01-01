package scheduler

import (
	"errors"
	"testing"
)

func TestRefusalsAreTyped(t *testing.T) {
	gs := NewGlobalScheduler()
	for _, id := range []string{"queued", "cancelled"} {
		if err := gs.Enqueue(&Job{ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	gs.Cancel("cancelled")
	requeue := func(id string) error { _, err := gs.Requeue(id, true); return err }
	full := NewGlobalScheduler()
	full.MaxQueueSize = 1
	if err := full.Enqueue(&Job{ID: "a"}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		err  error
		want Refusal
	}{
		{"duplicate", gs.Enqueue(&Job{ID: "queued"}), ErrJobExists},
		{"duplicate in a batch", gs.EnqueueBatch([]*Job{{ID: "queued"}}), ErrJobExists},
		{"full", full.Enqueue(&Job{ID: "b"}), ErrQueueFull},
		{"full for a batch", full.EnqueueBatch([]*Job{{ID: "b"}}), ErrQueueFull},
		{"requeue unknown", requeue("nobody"), ErrJobNotFound},
		{"requeue queued", requeue("queued"), ErrAlreadyQueued},
		{"requeue cancelled", requeue("cancelled"), ErrJobCancelled},
	}
	for _, tc := range tests {
		var refusal Refusal
		if !errors.Is(tc.err, tc.want) || !errors.As(tc.err, &refusal) {
			t.Errorf("%s: err = %v, want %v", tc.name, tc.err, tc.want)
		}
	}
}
