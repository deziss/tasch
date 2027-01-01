package daemon

import (
	"context"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/api/v1/v1connect"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
)

// httpClientWithToken calls the HTTP API with a bearer token, or with none when it is empty.
func httpClientWithToken(base, token string) v1connect.SchedulerServiceClient {
	client := &http.Client{Transport: bearerTransport{token: token}}
	return v1connect.NewSchedulerServiceClient(client, base)
}

type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// TestHTTPLogStreamRequiresAuth is the regression test for the log stream being open: the auth
// interceptor only covered unary calls, and a handler with no principal saw an anonymous admin, so
// anyone who could reach the port and knew a job ID could read its output.
func TestHTTPLogStreamRequiresAuth(t *testing.T) {
	m := newTestMaster(t, func(cfg *config.Config) {
		cfg.API.Enabled = true
		cfg.Auth.Enabled = true
		cfg.Auth.Principals = []config.Principal{
			{Name: "alice", Role: "user", Token: "alice-tok"},
			{Name: "bob", Role: "user", Token: "bob-tok"},
		}
	})
	authn, err := auth.New(m.cfg)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	base := "http://" + startHTTPAPIOnFreePort(t, m.schedulerServer, m.cfg, authn)
	id := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo secret"})

	for _, tc := range []struct {
		name, token string
		want        connect.Code // 0 means the stream must open
	}{
		{"no token", "", connect.CodeUnauthenticated},
		{"wrong token", "nope", connect.CodeUnauthenticated},
		{"another user", "bob-tok", connect.CodeNotFound},
		{"the owner", "alice-tok", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stream, err := httpClientWithToken(base, tc.token).StreamLogs(ctx,
				connect.NewRequest(&pb.LogStreamRequest{JobId: id}))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			got := stream.Receive()
			if tc.want == 0 {
				if !got {
					t.Fatalf("the owner received no log line: %v", stream.Err())
				}
				return
			}
			if got {
				t.Fatalf("received a log line: %q", stream.Msg().Message)
			}
			if code := connect.CodeOf(stream.Err()); code != tc.want {
				t.Errorf("code = %s (%v), want %s", code, stream.Err(), tc.want)
			}
		})
	}
}

// TestReportResultRejectsAMissingAttempt: attempt 0 once meant "a worker predating the field", and
// accepting it let any result skip the fence that discards superseded dispatches.
func TestReportResultRejectsAMissingAttempt(t *testing.T) {
	m := newTestMaster(t)
	id := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "true"})
	m.startJob(t, id, "node-1")

	if _, err := m.ReportResult(adminCtx(), &pb.ReportResultRequest{
		JobId: id, WorkerNode: "node-1", Success: true, Output: "forged",
	}); err != nil {
		t.Fatalf("ReportResult: %v", err)
	}
	job, _ := m.queue.GetJob(id)
	if job.State != "RUNNING" {
		t.Errorf("state = %s, want RUNNING: a result with no attempt was applied", job.State)
	}
}
