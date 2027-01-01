package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	jupyterPIDFile = "/tmp/tasch-jupyter.pid"
	jupyterLogFile = "/tmp/tasch-jupyter.log"
	vscodePIDFile  = "/tmp/tasch-vscode.pid"
	vscodeLogFile  = "/tmp/tasch-vscode.log"
)

// PortRange defines an inclusive range of host ports available for an IDE service.
type PortRange struct {
	Start int
	End   int
}

// PortAllocator assigns unused ports within configured ranges.
type PortAllocator struct {
	mu   sync.Mutex
	used map[int]bool
}

// NewPortAllocator creates a PortAllocator seeded with already-claimed ports.
func NewPortAllocator(initial ...int) *PortAllocator {
	used := make(map[int]bool, len(initial))
	for _, p := range initial {
		if p > 0 {
			used[p] = true
		}
	}
	return &PortAllocator{used: used}
}

// Allocate picks the first free port in r and marks it as used.
func (pa *PortAllocator) Allocate(r PortRange) (int, error) {
	pa.mu.Lock()
	defer pa.mu.Unlock()
	if r.Start <= 0 || r.End < r.Start {
		return 0, fmt.Errorf("invalid port range %d-%d", r.Start, r.End)
	}
	for p := r.Start; p <= r.End; p++ {
		if !pa.used[p] {
			pa.used[p] = true
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free ports remaining in range %d-%d", r.Start, r.End)
}

// Release returns a port to the pool.
func (pa *PortAllocator) Release(port int) {
	if port <= 0 {
		return
	}
	pa.mu.Lock()
	defer pa.mu.Unlock()
	delete(pa.used, port)
}

// generateToken creates a random hex token for IDE authentication.
func generateToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// startJupyter launches JupyterLab inside the workspace container.
func startJupyter(ctx context.Context, rt ContainerRuntime, ws *Workspace) error {
	if ws.ContainerID == "" || ws.State != StateRunning {
		return fmt.Errorf("workspace %s is not running", ws.ID)
	}
	if ws.Jupyter == nil || ws.Jupyter.Port <= 0 {
		return fmt.Errorf("workspace %s has no allocated Jupyter port", ws.ID)
	}
	if ws.Jupyter.Token == "" {
		tok, err := generateToken(24)
		if err != nil {
			return err
		}
		ws.Jupyter.Token = tok
	}

	portStr := strconv.Itoa(ws.Jupyter.Port)
	script := fmt.Sprintf(
		`nohup jupyter lab --no-browser --ip=0.0.0.0 --port=%s --ServerApp.base_url=/ --notebook-dir=%s >%s 2>&1 & echo $! > %s`,
		portStr, ws.WorkDir, jupyterLogFile, jupyterPIDFile,
	)
	env := map[string]string{"JUPYTER_TOKEN": ws.Jupyter.Token}
	if _, err := rt.Exec(ctx, ws.ContainerID, []string{"sh", "-c", script}, env, false); err != nil {
		ws.Jupyter.Running = false
		ws.Jupyter.Error = err.Error()
		return fmt.Errorf("start jupyterlab: %w", err)
	}

	host := ws.Jupyter.Host
	if host == "" {
		host = "127.0.0.1"
	}
	ws.Jupyter.Enabled = true
	ws.Jupyter.Running = true
	ws.Jupyter.StartedAt = time.Now().UTC()
	ws.Jupyter.URL = fmt.Sprintf("http://%s/?token=%s", net.JoinHostPort(host, portStr), ws.Jupyter.Token)
	ws.Jupyter.Error = ""
	return nil
}

// stopJupyter stops JupyterLab inside the workspace container.
func stopJupyter(ctx context.Context, rt ContainerRuntime, ws *Workspace) error {
	if ws.Jupyter == nil {
		return nil
	}
	if ws.ContainerID != "" && ws.State == StateRunning {
		script := fmt.Sprintf(`if [ -f %s ]; then kill $(cat %s) 2>/dev/null || true; rm -f %s; fi`,
			jupyterPIDFile, jupyterPIDFile, jupyterPIDFile)
		_, _ = rt.Exec(ctx, ws.ContainerID, []string{"sh", "-c", script}, nil, false)
	}
	ws.Jupyter.Running = false
	ws.Jupyter.Error = ""
	return nil
}

// checkJupyter probes whether the JupyterLab process is alive inside the container.
func checkJupyter(ctx context.Context, rt ContainerRuntime, ws *Workspace) bool {
	if ws.Jupyter == nil || ws.ContainerID == "" || ws.State != StateRunning {
		return false
	}
	script := fmt.Sprintf(`test -f %s && kill -0 $(cat %s) 2>/dev/null`, jupyterPIDFile, jupyterPIDFile)
	res, err := rt.Exec(ctx, ws.ContainerID, []string{"sh", "-c", script}, nil, false)
	running := err == nil && res != nil && res.ExitCode == 0
	ws.Jupyter.Running = running
	return running
}

// startVSCode launches code-server (VS Code in browser) inside the workspace container.
func startVSCode(ctx context.Context, rt ContainerRuntime, ws *Workspace) error {
	if ws.ContainerID == "" || ws.State != StateRunning {
		return fmt.Errorf("workspace %s is not running", ws.ID)
	}
	if ws.VSCode == nil || ws.VSCode.Port <= 0 {
		return fmt.Errorf("workspace %s has no allocated VS Code port", ws.ID)
	}
	if ws.VSCode.Token == "" {
		tok, err := generateToken(16)
		if err != nil {
			return err
		}
		ws.VSCode.Token = tok
	}

	portStr := strconv.Itoa(ws.VSCode.Port)
	script := fmt.Sprintf(
		`nohup code-server --bind-addr 0.0.0.0:%s --auth password %s >%s 2>&1 & echo $! > %s`,
		portStr, ws.WorkDir, vscodeLogFile, vscodePIDFile,
	)
	env := map[string]string{"PASSWORD": ws.VSCode.Token}
	if _, err := rt.Exec(ctx, ws.ContainerID, []string{"sh", "-c", script}, env, false); err != nil {
		ws.VSCode.Running = false
		ws.VSCode.Error = err.Error()
		return fmt.Errorf("start vs code (code-server): %w", err)
	}

	host := ws.VSCode.Host
	if host == "" {
		host = "127.0.0.1"
	}
	ws.VSCode.Enabled = true
	ws.VSCode.Running = true
	ws.VSCode.StartedAt = time.Now().UTC()
	ws.VSCode.URL = fmt.Sprintf("http://%s/", net.JoinHostPort(host, portStr))
	ws.VSCode.Error = ""
	return nil
}

// stopVSCode stops code-server inside the workspace container.
func stopVSCode(ctx context.Context, rt ContainerRuntime, ws *Workspace) error {
	if ws.VSCode == nil {
		return nil
	}
	if ws.ContainerID != "" && ws.State == StateRunning {
		script := fmt.Sprintf(`if [ -f %s ]; then kill $(cat %s) 2>/dev/null || true; rm -f %s; fi`,
			vscodePIDFile, vscodePIDFile, vscodePIDFile)
		_, _ = rt.Exec(ctx, ws.ContainerID, []string{"sh", "-c", script}, nil, false)
	}
	ws.VSCode.Running = false
	ws.VSCode.Error = ""
	return nil
}

// checkVSCode probes whether code-server is alive inside the container.
func checkVSCode(ctx context.Context, rt ContainerRuntime, ws *Workspace) bool {
	if ws.VSCode == nil || ws.ContainerID == "" || ws.State != StateRunning {
		return false
	}
	script := fmt.Sprintf(`test -f %s && kill -0 $(cat %s) 2>/dev/null`, vscodePIDFile, vscodePIDFile)
	res, err := rt.Exec(ctx, ws.ContainerID, []string{"sh", "-c", script}, nil, false)
	running := err == nil && res != nil && res.ExitCode == 0
	ws.VSCode.Running = running
	return running
}

// sanitizeContainerName builds a Docker-safe container name from workspace ID and name.
func sanitizeContainerName(id, name string) string {
	clean := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, name)
	if clean == "" {
		return "tasch-ws-" + id
	}
	if len(clean) > 32 {
		clean = clean[:32]
	}
	return fmt.Sprintf("tasch-ws-%s-%s", clean, id)
}
