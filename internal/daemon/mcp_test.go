package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"github.com/deziss/tasch/internal/auth"
	"github.com/deziss/tasch/internal/config"
)

const (
	mcpTokUser  = "tok-user-alice-0123456789"
	mcpTokBob   = "tok-user-bob-0123456789ab"
	mcpTokAdmin = "tok-admin-root-0123456789a"
	mcpTokWork  = "tok-worker-node1-0123456789"
)

func mcpAuth(t *testing.T) *auth.Authenticator {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Auth.Enabled = true
	cfg.Auth.Principals = []config.Principal{
		{Name: "alice", Token: mcpTokUser, Role: string(auth.RoleUser)},
		{Name: "bob", Token: mcpTokBob, Role: string(auth.RoleUser)},
		{Name: "root", Token: mcpTokAdmin, Role: string(auth.RoleAdmin)},
		{Name: "node1", Token: mcpTokWork, Role: string(auth.RoleWorker)},
	}
	a, err := auth.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func mcpServer(t *testing.T, writes bool) (*httptest.Server, *testMaster) {
	t.Helper()
	m := newTestMaster(t)
	ts := httptest.NewServer(newMCPHandler(m.schedulerServer, mcpAuth(t), writes))
	t.Cleanup(ts.Close)
	return ts, m
}

// mcpSend posts one JSON-RPC message and returns the status, headers and decoded body.
func mcpSend(t *testing.T, url, bearer string, msg any) (int, http.Header, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(msg)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	if bearer != "" {
		req.Header.Set("Authorization", bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") && len(body) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode %q: %v", body, err)
		}
	}
	return resp.StatusCode, resp.Header, out
}

// mcpCall runs one tool and returns its result object (or the RPC error).
func mcpCall(t *testing.T, url, bearer, name string, args map[string]any) map[string]any {
	t.Helper()
	status, _, out := mcpSend(t, url, bearer, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call %s: HTTP %d", name, status)
	}
	if e, ok := out["error"]; ok {
		return map[string]any{"rpc_error": e}
	}
	res, _ := out["result"].(map[string]any)
	return res
}

func toolNamesOf(out map[string]any) []string {
	res, _ := out["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	var names []string
	for _, x := range list {
		m, _ := x.(map[string]any)
		n, _ := m["name"].(string)
		names = append(names, n)
	}
	return names
}

func hasString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func TestMCPEnabledNeedsFlagAndAuth(t *testing.T) {
	on := mcpAuth(t)
	off := &auth.Authenticator{}
	cases := []struct {
		name  string
		mcp   bool
		authn *auth.Authenticator
		want  bool
	}{
		{"default off", false, on, false},
		{"flag without auth", true, off, false},
		{"flag with auth", true, on, true},
	}
	for _, c := range cases {
		cfg := config.DefaultConfig()
		cfg.API.MCP = c.mcp
		if got := mcpEnabled(cfg, c.authn); got != c.want {
			t.Errorf("%s: mcpEnabled = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestMCPKeyChecks(t *testing.T) {
	ts, _ := mcpServer(t, false)
	ping := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}
	cases := []struct {
		name   string
		bearer string
		want   int
	}{
		{"no key", "", http.StatusUnauthorized},
		{"wrong key", "Bearer nope", http.StatusUnauthorized},
		{"bare token without Bearer", mcpTokUser, http.StatusUnauthorized},
		{"worker key refused", "Bearer " + mcpTokWork, http.StatusForbidden},
		{"user key", "Bearer " + mcpTokUser, http.StatusOK},
		{"admin key", "Bearer " + mcpTokAdmin, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status, hdr, _ := mcpSend(t, ts.URL, c.bearer, ping)
			if status != c.want {
				t.Fatalf("HTTP %d, want %d", status, c.want)
			}
			if status == http.StatusUnauthorized && hdr.Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("401 without WWW-Authenticate: Bearer")
			}
		})
	}

	// The key in the query string is not read here.
	status, _, _ := mcpSend(t, ts.URL+"?token="+mcpTokUser, "", ping)
	if status != http.StatusUnauthorized {
		t.Fatalf("key in query string: HTTP %d, want 401", status)
	}
}

func TestMCPMethodAndOrigin(t *testing.T) {
	ts, _ := mcpServer(t, false)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL, nil)
	req.Header.Set("Authorization", "Bearer "+mcpTokUser)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: HTTP %d, want 405", resp.StatusCode)
	}

	raw := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer "+mcpTokUser)
	r.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign Origin: HTTP %d, want 403", resp.StatusCode)
	}

	big := bytes.Repeat([]byte("a"), 2<<20)
	r, _ = http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL, bytes.NewReader(big))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Authorization", "Bearer "+mcpTokUser)
	resp, err = http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("2 MiB body accepted")
	}
}

func TestMCPToolListFollowsWriteSwitch(t *testing.T) {
	reads := []string{"cluster_status", "list_nodes", "list_jobs", "get_job", "tail_job_logs", "list_reservations"}
	for _, writes := range []bool{false, true} {
		ts, _ := mcpServer(t, writes)
		_, _, out := mcpSend(t, ts.URL, "Bearer "+mcpTokUser, map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
		names := toolNamesOf(out)
		for _, r := range reads {
			if !hasString(names, r) {
				t.Errorf("writes=%v: missing read tool %s (got %v)", writes, r, names)
			}
		}
		if hasString(names, "cancel_job") != writes {
			t.Errorf("writes=%v: cancel_job listed = %v (got %v)", writes, !writes, names)
		}
		for _, n := range names {
			if strings.Contains(n, "submit") {
				t.Errorf("a submit tool is listed: %s", n)
			}
		}
	}
}

func TestMCPOwnershipAndTools(t *testing.T) {
	ts, m := mcpServer(t, true)
	ctxBob := userCtx("bob")
	bobJob := m.submit(t, ctxBob, &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo bob"})
	aliceJob := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo alice"})

	aliceBearer := "Bearer " + mcpTokUser
	rootBearer := "Bearer " + mcpTokAdmin

	t.Run("list_jobs shows only the caller's jobs unless admin", func(t *testing.T) {
		res := mcpCall(t, ts.URL, aliceBearer, "list_jobs", map[string]any{})
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), aliceJob) {
			t.Fatalf("alice does not see her own job: %s", raw)
		}
		if strings.Contains(string(raw), bobJob) {
			t.Fatalf("alice sees bob's job: %s", raw)
		}
		res = mcpCall(t, ts.URL, rootBearer, "list_jobs", map[string]any{})
		raw, _ = json.Marshal(res)
		if !strings.Contains(string(raw), bobJob) {
			t.Fatalf("admin does not see bob's job: %s", raw)
		}
	})

	t.Run("get_job of another user's job is not found", func(t *testing.T) {
		res := mcpCall(t, ts.URL, aliceBearer, "get_job", map[string]any{"job_id": bobJob})
		if res["isError"] != true || !strings.Contains(fmt.Sprint(res), "not found") {
			t.Fatalf("alice get_job bob's job: %v", res)
		}
		unknown := mcpCall(t, ts.URL, aliceBearer, "get_job", map[string]any{"job_id": "never"})
		if got := strings.ReplaceAll(fmt.Sprint(res), bobJob, "never"); got != fmt.Sprint(unknown) {
			t.Fatalf("a hidden job gives %s, an unknown one %v", got, unknown)
		}
		res = mcpCall(t, ts.URL, aliceBearer, "get_job", map[string]any{"job_id": aliceJob})
		if res["isError"] == true {
			t.Fatalf("alice get_job own job: %v", res)
		}
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), "outputOmitted") {
			t.Fatalf("get_job does not say output is omitted: %s", raw)
		}
	})

	t.Run("cancel_job is ownership-checked", func(t *testing.T) {
		res := mcpCall(t, ts.URL, aliceBearer, "cancel_job", map[string]any{"job_id": bobJob})
		if res["isError"] != true {
			t.Fatalf("alice cancelled bob's job: %v", res)
		}
		res = mcpCall(t, ts.URL, aliceBearer, "cancel_job", map[string]any{"job_id": aliceJob})
		if res["isError"] == true {
			t.Fatalf("alice cancel own job: %v", res)
		}
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), "CANCELLED") {
			t.Fatalf("own job not cancelled: %s", raw)
		}
	})

	t.Run("every other read tool answers", func(t *testing.T) {
		for _, c := range []struct {
			name string
			args map[string]any
		}{
			{"cluster_status", map[string]any{}},
			{"list_nodes", map[string]any{}},
			{"list_reservations", map[string]any{}},
		} {
			res := mcpCall(t, ts.URL, aliceBearer, c.name, c.args)
			if _, rpc := res["rpc_error"]; rpc || res["isError"] == true {
				t.Errorf("%s: %v", c.name, res)
			}
		}
	})
}

func TestMCPTailIsCappedAndUntrusted(t *testing.T) {
	ts, m := mcpServer(t, false)
	job := m.submit(t, userCtx("alice"), &pb.SubmitJobRequest{CelRequirement: "true", Command: "echo"})
	big := strings.Repeat("é", 800) // 1600 bytes: over the per-line cap
	m.logMu.Lock()
	for i := 0; i < 300; i++ {
		m.logStore[job] = append(m.logStore[job], &pb.LogMessage{JobId: job, Level: "INFO", Message: fmt.Sprintf("line %d %s", i, big)})
	}
	m.logMu.Unlock()

	res := mcpCall(t, ts.URL, "Bearer "+mcpTokUser, "tail_job_logs", map[string]any{"job_id": job, "lines": 200})
	if res["isError"] == true {
		t.Fatalf("tail: %v", res)
	}
	obj, _ := res["structuredContent"].(map[string]any)
	if obj["trust"] != "untrusted" || obj["notice"] == nil {
		t.Fatalf("tail is not marked untrusted: %v", obj)
	}
	if obj["truncated"] != true {
		t.Fatalf("tail should report truncation: %v", obj["truncated"])
	}
	lines, _ := obj["lines"].([]any)
	if len(lines) == 0 || len(lines) > mcpMaxLimit {
		t.Fatalf("returned %d lines, want 1..%d", len(lines), mcpMaxLimit)
	}
	total := 0
	for _, l := range lines {
		msg, _ := l.(map[string]any)["message"].(string)
		total += len(msg)
		if len(msg) > mcpMaxLineBytes+4 {
			t.Fatalf("a line is %d bytes, over the cap", len(msg))
		}
	}
	if total > mcpMaxTailBytes {
		t.Fatalf("tail is %d bytes, over %d", total, mcpMaxTailBytes)
	}
	last, _ := lines[len(lines)-1].(map[string]any)["message"].(string)
	if !strings.HasPrefix(last, "line 299 ") {
		t.Fatalf("tail is not the newest lines: last = %.20q", last)
	}

	other := mcpCall(t, ts.URL, "Bearer "+mcpTokBob, "tail_job_logs", map[string]any{"job_id": job})
	if other["isError"] != true {
		t.Fatalf("bob tailed alice's logs: %v", other)
	}
}

func TestMCPBadArgumentsAndWorkerRefusal(t *testing.T) {
	ts, _ := mcpServer(t, true)
	bearer := "Bearer " + mcpTokUser
	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"unknown field", "list_jobs", map[string]any{"command": "rm -rf /"}},
		{"bad job id", "get_job", map[string]any{"job_id": "../../etc/passwd"}},
		{"limit too big", "list_jobs", map[string]any{"limit": 9000}},
		{"lines zero is out of range", "tail_job_logs", map[string]any{"job_id": "x", "lines": -2}},
		{"cancel without id", "cancel_job", map[string]any{}},
	}
	for _, c := range cases {
		res := mcpCall(t, ts.URL, bearer, c.tool, c.args)
		if res["isError"] != true {
			t.Errorf("%s: want isError, got %v", c.name, res)
		}
	}
	status, _, _ := mcpSend(t, ts.URL, "Bearer "+mcpTokWork, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if status != http.StatusForbidden {
		t.Fatalf("worker key: HTTP %d, want 403", status)
	}
}

// The mount itself: startHTTPAPI on a real listener, with the switches as an operator sets them.
func TestMCPMountedOnTheHTTPAPIListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	m := newTestMaster(t)
	authn := mcpAuth(t)
	cfg := config.DefaultConfig()
	cfg.API.Enabled = true
	cfg.API.Bind = addr
	cfg.API.MCP = true
	srv := startHTTPAPI(m.schedulerServer, cfg, authn, nil)
	if srv == nil {
		t.Fatal("HTTP API did not start")
	}
	t.Cleanup(func() { _ = srv.Close() })

	waitForListener(t, addr)
	url := "http://" + addr + "/mcp"
	status, _, out := mcpSend(t, url, "Bearer "+mcpTokUser, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if status != http.StatusOK {
		t.Fatalf("/mcp on the listener: HTTP %d", status)
	}
	if !hasString(toolNamesOf(out), "list_jobs") {
		t.Fatalf("tools/list on the listener: %v", out)
	}

	status, _, _ = mcpSend(t, url, "Bearer nope", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong key on the listener: HTTP %d, want 401", status)
	}

	// With the switch off, the same listener has no /mcp route.
	cfg.API.MCP = false
	off := startHTTPAPIOnFreePort(t, m.schedulerServer, cfg, authn)
	status, _, _ = mcpSend(t, "http://"+off+"/mcp", "Bearer "+mcpTokUser, map[string]any{"jsonrpc": "2.0", "id": 3, "method": "ping"})
	if status != http.StatusNotFound {
		t.Fatalf("api.mcp off: HTTP %d, want 404", status)
	}
}

func startHTTPAPIOnFreePort(t *testing.T, srv *schedulerServer, cfg *config.Config, authn *auth.Authenticator) string {
	t.Helper()
	// Below the range the OS gives to outgoing connections, or one of those could take the port before
	// the API does.
	var addr string
	for {
		addr = fmt.Sprintf("127.0.0.1:%d", 15000+rand.IntN(17000))
		if ln, err := net.Listen("tcp", addr); err == nil {
			_ = ln.Close()
			break
		}
	}
	cfg.API.Bind = addr
	s := startHTTPAPI(srv, cfg, authn, nil)
	t.Cleanup(func() { _ = s.Close() })
	waitForListener(t, addr)
	return addr
}

// waitForListener returns once addr accepts a TCP connection. startHTTPAPI serves from a
// goroutine, so the first request can otherwise beat the bind.
func waitForListener(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("listener %s never came up: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
