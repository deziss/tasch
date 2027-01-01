package daemon

import (
	"context"
	"testing"
)

func TestJobRunsKeepsAttemptsApart(t *testing.T) {
	r := newJobRuns()
	first, ok := r.begin(context.Background(), "j", 1)
	if !ok {
		t.Fatal("the first attempt was refused")
	}
	if _, ok := r.begin(context.Background(), "j", 1); ok {
		t.Error("a repeated dispatch was accepted")
	}
	second, ok := r.begin(context.Background(), "j", 2)
	if !ok {
		t.Fatal("the second attempt was refused")
	}
	if _, ok := r.begin(context.Background(), "j", 1); ok {
		t.Error("a dispatch older than the running one was accepted")
	}

	// The master stops the first attempt, which ends while the second one goes on.
	r.cancel("j", 1)
	if first.Err() == nil || second.Err() != nil {
		t.Fatalf("after cancelling attempt 1: first %v, second %v", first.Err(), second.Err())
	}
	r.end("j", 1)
	claims := r.snapshot()
	if len(claims) != 1 || claims[0].Attempt != 2 || claims[0].StartTime == 0 {
		t.Errorf("claims = %v, want attempt 2 only", claims)
	}
	r.cancel("j", 2)
	if second.Err() == nil {
		t.Error("the second attempt can no longer be cancelled")
	}
	r.end("j", 2)
	if claims := r.snapshot(); len(claims) != 0 {
		t.Errorf("claims = %v, want none", claims)
	}
}

func TestJobRunsClaimsTheLatestAttempt(t *testing.T) {
	r := newJobRuns()
	r.begin(context.Background(), "j", 1)
	r.begin(context.Background(), "j", 2)
	if claims := r.snapshot(); len(claims) != 1 || claims[0].Attempt != 2 {
		t.Errorf("claims = %v, want attempt 2 only", claims)
	}
}

// Masters before v0.11.2 may send a cancel without an attempt.
func TestJobRunsCancelsAllWithoutAnAttempt(t *testing.T) {
	r := newJobRuns()
	first, _ := r.begin(context.Background(), "j", 1)
	second, _ := r.begin(context.Background(), "j", 2)
	other, _ := r.begin(context.Background(), "k", 1)
	r.cancel("j", 0)
	if first.Err() == nil || second.Err() == nil || other.Err() != nil {
		t.Errorf("first %v, second %v, other job %v", first.Err(), second.Err(), other.Err())
	}
}
