//go:build chaos

package chaos

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	pb "github.com/deziss/tasch/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
)

// workerName is the one worker's node name.
const workerName = "chaos-worker"

// cluster is a master and, if the scenario wants one, a worker behind a recording proxy.
type cluster struct {
	t   *testing.T
	dir string

	// masterData is the master's data directory as this process sees it.
	masterData string
	masterHome string // the same directory as the master sees it
	masterLog  *logFile
	wrapper    []string // what the master runs under, such as strace

	maxRetries                        int
	gossipPort, grpcPort, metricsPort int
	workerMetricsPort                 int

	conn   *grpc.ClientConn
	client pb.SchedulerServiceClient

	procMu sync.Mutex // the proxy's hooks kill the master from their own goroutines
	master *process
	worker *process
	proxy  *proxy
}

// newCluster prepares directories, ports and configuration. It starts nothing.
func newCluster(t *testing.T, maxRetries int) *cluster {
	t.Helper()
	dir, err := os.MkdirTemp(*flagDir, "tasch-chaos-"+strings.ReplaceAll(t.Name(), "/", "-")+"-")
	if err != nil {
		t.Fatal(err)
	}
	if dir, err = filepath.Abs(dir); err != nil {
		t.Fatal(err)
	}
	c := &cluster{t: t, dir: dir, masterData: filepath.Join(dir, "master"), maxRetries: maxRetries}
	c.masterHome = c.masterData
	t.Cleanup(func() {
		if t.Failed() || *flagKeep {
			t.Logf("data and logs are kept in %s", dir)
			return
		}
		_ = os.RemoveAll(dir)
	})
	for _, sub := range []string{"master", "worker"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c.masterLog = openLog(t, filepath.Join(dir, "master.log"))

	c.gossipPort, c.grpcPort = freePort(t), freePort(t)
	c.metricsPort, c.workerMetricsPort = freePort(t), freePort(t)
	c.proxy = newProxy(t, c)
	c.writeConfig("master", c.grpcPort, c.metricsPort, "")
	c.writeConfig("worker", c.proxy.port, c.workerMetricsPort, "")

	c.conn = dialMaster(t, c.grpcPort)
	c.client = pb.NewSchedulerServiceClient(c.conn)
	t.Cleanup(c.stopAll)
	if deadline, ok := t.Deadline(); ok {
		// The test binary panics at its deadline without running cleanups.
		timer := time.AfterFunc(time.Until(deadline)-15*time.Second, c.stopAll)
		t.Cleanup(func() { timer.Stop() })
	}
	return c
}

func (c *cluster) writeConfig(role string, grpcPort, metrics int, join string) {
	text := fmt.Sprintf(`role: %s
node_name: chaos-%s
master_addr: 127.0.0.1
metrics_bind: 127.0.0.1
max_queue_size: 0
max_retries: %d
gossip: {profile: local, join: [%s]}
ports: {gossip: %d, grpc: %d, metrics: %d}
`, role, role, c.maxRetries, join, c.gossipPort, grpcPort, metrics)
	if err := os.WriteFile(filepath.Join(c.dir, role+".yaml"), []byte(text), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func dialMaster(t *testing.T, port int) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", port),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			// Reconnect quickly: the master is away for a fraction of a second at a time.
			Backoff:           backoff.Config{BaseDelay: 10 * time.Millisecond, Multiplier: 1.2, MaxDelay: 100 * time.Millisecond},
			MinConnectTimeout: 2 * time.Second,
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// startMaster starts the master and waits until it answers.
func (c *cluster) startMaster() {
	c.t.Helper()
	p, err := startTasch(c.wrapper, filepath.Join(c.dir, "master.yaml"), c.masterHome, c.masterLog)
	if err != nil {
		c.t.Fatalf("harness: %v; see %s", err, c.masterLog.path)
	}
	c.procMu.Lock()
	c.master = p
	c.procMu.Unlock()

	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := c.client.ClusterStatus(ctx, &pb.ClusterStatusRequest{})
		cancel()
		if err == nil {
			return
		}
		if p.exited() {
			c.t.Fatalf("the master exited while starting; see %s", c.masterLog.path)
		}
		if time.Now().After(deadline) {
			c.t.Fatalf("the master does not answer after a minute: %v; see %s", err, c.masterLog.path)
		}
	}
}

// killMaster ends the master with SIGKILL and waits until it is gone.
func (c *cluster) killMaster() {
	c.signalMaster(syscall.SIGKILL)
	c.master.kill()
	kills.Add(1)
}

// signalMaster may be called from any goroutine.
func (c *cluster) signalMaster(sig syscall.Signal) {
	c.procMu.Lock()
	defer c.procMu.Unlock()
	if c.master != nil {
		c.master.signal(sig)
	}
}

// startWorker starts the worker and waits until the master sees it.
func (c *cluster) startWorker() {
	c.t.Helper()
	log := openLog(c.t, filepath.Join(c.dir, "worker.log"))
	p, err := startTasch(nil, filepath.Join(c.dir, "worker.yaml"), filepath.Join(c.dir, "worker"), log)
	if err != nil {
		c.t.Fatalf("harness: %v; see %s", err, log.path)
	}
	c.procMu.Lock()
	c.worker = p
	c.procMu.Unlock()
	c.eventually(30*time.Second, "the worker joins", func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		resp, err := c.client.WorkerStatus(ctx, &pb.WorkerStatusRequest{})
		return err == nil && resp.WorkerNodes[workerName] != "" && !resp.NodeState[workerName].GetDown() && c.proxy.connected.Load()
	})
}

// findWorkerAtStart makes the master contact the worker's gossip port whenever it starts.
//
// A restarted master otherwise learns of its workers only when they next exchange their full
// state with it, up to 15 seconds later, and starts no job until then. That would make most kill
// cycles idle. TestOutage covers how workers come back without this help.
func (c *cluster) findWorkerAtStart() {
	c.t.Helper()
	for _, port := range listeningPorts(c.worker.pid) {
		if port != c.workerMetricsPort {
			c.writeConfig("master", c.grpcPort, c.metricsPort, fmt.Sprintf(`"127.0.0.1:%d"`, port))
			return
		}
	}
	c.t.Fatal("harness: the worker's gossip port was not found")
}

func (c *cluster) stopAll() {
	// Jobs that wait for a gate give up once this file exists.
	_ = os.WriteFile(filepath.Join(c.dir, "stopped"), nil, 0o644)
	c.procMu.Lock()
	worker, master := c.worker, c.master
	c.procMu.Unlock()
	if worker != nil {
		worker.stop(3 * time.Second)
	}
	if master != nil {
		master.kill()
	}
}

// ready reports what the master's readiness endpoint says.
func (c *cluster) ready() bool {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/ready", c.metricsPort))
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// state returns a job's state as the API reports it.
func (c *cluster) state(id string) string {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := c.client.GetJobStatus(ctx, &pb.GetJobStatusRequest{JobId: id})
	if err != nil {
		c.t.Fatalf("harness: asking a running master for job %s: %v", id, err)
	}
	return resp.State
}

// submit submits one job and expects it to work: it is for setting a scene, not for load.
func (c *cluster) submit(req *pb.SubmitJobRequest) string {
	c.t.Helper()
	if req.CelRequirement == "" {
		req.CelRequirement = "true"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	resp, err := c.client.SubmitJob(ctx, req)
	if err != nil {
		c.t.Fatalf("submitting to a healthy master: %v", err)
	}
	return resp.JobId
}

// mustStillWork checks that the cluster as a whole recovered: a new job runs to its end.
func (c *cluster) mustStillWork() {
	c.t.Helper()
	id := c.submit(&pb.SubmitJobRequest{Command: c.record("probe"), Priority: 1})
	if !c.within(60*time.Second, func() bool { return c.state(id) == "COMPLETED" }) {
		c.t.Errorf("after the faults a new job did not run within a minute; it is %s", c.state(id))
	}
}

// within polls until cond holds, and reports whether it did in time.
func (c *cluster) within(limit time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(limit); ; time.Sleep(50 * time.Millisecond) {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

func (c *cluster) eventually(limit time.Duration, what string, cond func() bool) {
	c.t.Helper()
	if !c.within(limit, cond) {
		c.t.Fatalf("waited %s in vain: %s", limit, what)
	}
}

// --- what jobs do ---

// record is a job command that notes its own execution. The proxy tells the job its ID and attempt.
func (c *cluster) record(label string) string {
	return fmt.Sprintf(`echo "$CHAOS_JOB $CHAOS_ATTEMPT %s" >> '%s'`, label, c.runsFile())
}

func (c *cluster) runsFile() string { return filepath.Join(c.dir, "runs") }

// waitForGate is a job command that lasts until openGate, or until the test ends.
func (c *cluster) waitForGate(gate string) string {
	return fmt.Sprintf(`while [ ! -e '%s' ] && [ ! -e '%s' ]; do sleep 0.1; done`,
		filepath.Join(c.dir, gate), filepath.Join(c.dir, "stopped"))
}

func (c *cluster) openGate(gate string) {
	if err := os.WriteFile(filepath.Join(c.dir, gate), nil, 0o644); err != nil {
		c.t.Fatal(err)
	}
}

// execution is one line of the runs file.
type execution struct{ job, attempt, label string }

func (c *cluster) executions() []execution {
	raw, err := os.ReadFile(c.runsFile())
	if err != nil && !os.IsNotExist(err) {
		c.t.Fatal(err)
	}
	var out []execution
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if f := strings.Fields(line); len(f) == 3 {
			out = append(out, execution{f[0], f[1], f[2]})
		}
	}
	return out
}

// runsOf counts the executions with a label.
func (c *cluster) runsOf(label string) int {
	n := 0
	for _, e := range c.executions() {
		if e.label == label {
			n++
		}
	}
	return n
}

// --- small helpers ---

// logFile collects a process's output and can be searched.
type logFile struct {
	path string
	mu   sync.Mutex
	f    *os.File
}

func openLog(t *testing.T, path string) *logFile {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return &logFile{path: path, f: f}
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Write(p)
}

func (l *logFile) contains(text string) bool {
	raw, _ := os.ReadFile(l.path)
	return bytes.Contains(raw, []byte(text))
}

var (
	portMu    sync.Mutex
	portsUsed = map[int]bool{}
)

// freePort picks a port below the range the kernel uses for outgoing connections, so that it is
// still free each time the master comes back.
func freePort(t *testing.T) int {
	t.Helper()
	portMu.Lock()
	defer portMu.Unlock()
	for range 1000 {
		port := 15000 + rand.IntN(17000)
		if portsUsed[port] {
			continue
		}
		tcp, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}
		udp, err := net.ListenPacket("udp", fmt.Sprintf(":%d", port))
		_ = tcp.Close()
		if err != nil {
			continue
		}
		_ = udp.Close()
		portsUsed[port] = true
		return port
	}
	t.Fatal("harness: no free port")
	return 0
}
