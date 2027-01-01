package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"

	pb "github.com/deziss/tasch/api/v1"
	"google.golang.org/grpc"
)

// fakeScheduler records the cancels it is asked for. A job called "bad" cannot be cancelled.
type fakeScheduler struct {
	pb.SchedulerServiceClient
	single []string
	bulk   []*pb.CancelJobsRequest
}

func (f *fakeScheduler) CancelJob(_ context.Context, r *pb.CancelJobRequest, _ ...grpc.CallOption) (*pb.CancelJobResponse, error) {
	f.single = append(f.single, r.JobId)
	return &pb.CancelJobResponse{JobId: r.JobId, Status: "CANCELLED", Message: "Cancelled"}, nil
}

func (f *fakeScheduler) CancelJobs(_ context.Context, r *pb.CancelJobsRequest, _ ...grpc.CallOption) (*pb.CancelJobsResponse, error) {
	f.bulk = append(f.bulk, r)
	resp := &pb.CancelJobsResponse{}
	for _, id := range r.JobIds {
		if id == "bad" {
			resp.Failed++
			resp.Failures = append(resp.Failures, &pb.CancelFailure{JobId: id, Message: "job bad not found"})
			continue
		}
		resp.Cancelled++
	}
	return resp, nil
}

func TestCancelArguments(t *testing.T) {
	for name, tc := range map[string]struct {
		ids          []string
		array, group string
		ok           bool
	}{
		"nothing":       {},
		"one":           {ids: []string{"a"}, ok: true},
		"several":       {ids: []string{"a", "b"}, ok: true},
		"array":         {array: "a", ok: true},
		"group":         {group: "g", ok: true},
		"ID and array":  {ids: []string{"a"}, array: "b"},
		"array + group": {array: "a", group: "g"},
	} {
		f := &fakeScheduler{}
		err := cancelJobs(context.Background(), f, &strings.Builder{}, tc.ids, tc.array, tc.group)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.ok && len(f.single)+len(f.bulk) != 0 {
			t.Errorf("%s: cancelled something anyway", name)
		}
	}
}

// A single cancel keeps using the old call, so that it works with an older master.
func TestCancelOneJobUsesTheOldCall(t *testing.T) {
	f, out := &fakeScheduler{}, &strings.Builder{}
	if err := cancelJobs(context.Background(), f, out, []string{"a"}, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(f.single) != 1 || len(f.bulk) != 0 || out.String() != "Job a: CANCELLED — Cancelled\n" {
		t.Errorf("single %v, bulk %v, printed %q", f.single, f.bulk, out)
	}
}

func TestCancelManyJobsInBatches(t *testing.T) {
	ids := []string{"bad"}
	for i := range 2100 {
		ids = append(ids, fmt.Sprint(i))
	}
	f, out := &fakeScheduler{}, &strings.Builder{}
	err := cancelJobs(context.Background(), f, out, ids, "", "")
	if err == nil || !strings.Contains(err.Error(), "1 job") {
		t.Errorf("error = %v, want one that counts the failure", err)
	}
	if len(f.bulk) != 3 || len(f.bulk[0].JobIds) != 1000 || len(f.bulk[2].JobIds) != 101 {
		t.Errorf("%d requests", len(f.bulk))
	}
	if !strings.Contains(out.String(), "2100 cancelled") || !strings.Contains(out.String(), "bad: job bad not found") {
		t.Errorf("printed %q", out)
	}
}
