package workspace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MountSpec describes a bind mount from host to container.
type MountSpec struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// PortMapping maps a host port to a container port.
type PortMapping struct {
	HostIP        string // address to publish on; empty means every interface
	HostPort      int
	ContainerPort int
	Protocol      string // tcp (default) or udp
}

// RunSpec describes the Docker container configuration for a workspace.
type RunSpec struct {
	Name     string
	Image    string
	WorkDir  string
	Env      map[string]string
	Mounts   []MountSpec
	Ports    []PortMapping
	GPUs     int
	CPUs     int
	MemoryMB int64
	Command  []string
	Labels   map[string]string
}

// ContainerInfo summarizes a container's runtime state from `docker inspect`.
type ContainerInfo struct {
	ID       string
	Running  bool
	Status   string
	ExitCode int
}

// ExecResult holds the output of a command executed inside a running container.
type ExecResult struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// ContainerRuntime abstracts container lifecycle operations for testability and portability.
type ContainerRuntime interface {
	RunContainer(ctx context.Context, spec RunSpec) (string, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, timeout time.Duration) error
	RemoveContainer(ctx context.Context, id string, force bool) error
	InspectContainer(ctx context.Context, id string) (*ContainerInfo, error)
	Exec(ctx context.Context, id string, cmd []string, env map[string]string, detach bool) (*ExecResult, error)
	Logs(ctx context.Context, id string, tail int) (string, error)
}

// DockerCLI implements ContainerRuntime by invoking the `docker` CLI.
type DockerCLI struct {
	Binary string
}

// NewDockerCLI returns a DockerCLI using "docker" on PATH (or a custom binary path).
func NewDockerCLI(binary string) *DockerCLI {
	if binary == "" {
		binary = "docker"
	}
	return &DockerCLI{Binary: binary}
}

// pidsLimit stops a fork bomb in one workspace from taking the host down. It leaves room for
// notebooks that start many worker processes.
const pidsLimit = 4096

// keptCapabilities are added back after dropping every capability. They are what root inside the
// container needs to install packages and to use a home directory owned by the service account.
// What stays dropped compared with Docker's default includes raw sockets and device nodes.
var keptCapabilities = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETGID", "SETUID"}

// BuildRunArgs constructs the `docker run` argument slice for a RunSpec. The environment is read
// from envFile, which is omitted when empty: arguments are visible to every user on the host.
// Exported for deterministic unit testing of generated container flags.
func BuildRunArgs(spec RunSpec, envFile string) []string {
	args := []string{"run", "-d", "--name", spec.Name,
		"--security-opt", "no-new-privileges",
		"--pids-limit", strconv.Itoa(pidsLimit),
		"--cap-drop", "ALL",
	}
	for _, c := range keptCapabilities {
		args = append(args, "--cap-add", c)
	}
	if spec.WorkDir != "" {
		args = append(args, "-w", spec.WorkDir)
	}
	if spec.CPUs > 0 {
		args = append(args, "--cpus", strconv.Itoa(spec.CPUs))
	}
	if spec.MemoryMB > 0 {
		args = append(args, "--memory", fmt.Sprintf("%dm", spec.MemoryMB))
	}
	if spec.GPUs > 0 {
		args = append(args, "--gpus", strconv.Itoa(spec.GPUs))
	}

	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}

	for _, m := range spec.Mounts {
		bind := fmt.Sprintf("%s:%s", m.HostPath, m.ContainerPath)
		if m.ReadOnly {
			bind += ":ro"
		}
		args = append(args, "-v", bind)
	}

	for _, p := range spec.Ports {
		proto := p.Protocol
		if proto == "" {
			proto = "tcp"
		}
		host := strconv.Itoa(p.HostPort)
		if p.HostIP != "" {
			host = net.JoinHostPort(p.HostIP, host)
		}
		args = append(args, "-p", fmt.Sprintf("%s:%d/%s", host, p.ContainerPort, proto))
	}

	labelKeys := make([]string, 0, len(spec.Labels))
	for k := range spec.Labels {
		labelKeys = append(labelKeys, k)
	}
	sort.Strings(labelKeys)
	for _, k := range labelKeys {
		args = append(args, "--label", fmt.Sprintf("%s=%s", k, spec.Labels[k]))
	}

	args = append(args, spec.Image)
	if len(spec.Command) > 0 {
		args = append(args, spec.Command...)
	} else {
		// Keep workspace container alive for interactive IDE/exec sessions.
		args = append(args, "sleep", "infinity")
	}
	return args
}

// writeEnvFile writes env in Docker's KEY=value format to a file only this user can read. The
// returned function deletes it. An empty env needs no file and returns an empty path.
func writeEnvFile(env map[string]string) (path string, cleanup func(), err error) {
	if len(env) == 0 {
		return "", func() {}, nil
	}
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(env)) {
		// The format has no escaping, so a newline would start another variable.
		if strings.ContainsAny(k+env[k], "\r\n") {
			return "", nil, fmt.Errorf("environment variable %q contains a line break", k)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, env[k])
	}
	f, err := os.CreateTemp("", "tasch-env-*") // created with mode 0600
	if err != nil {
		return "", nil, fmt.Errorf("write container environment: %w", err)
	}
	cleanup = func() { _ = os.Remove(f.Name()) }
	_, err = f.WriteString(b.String())
	if err = errors.Join(err, f.Close()); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("write container environment: %w", err)
	}
	return f.Name(), cleanup, nil
}

func (d *DockerCLI) RunContainer(ctx context.Context, spec RunSpec) (string, error) {
	envFile, cleanup, err := writeEnvFile(spec.Env)
	if err != nil {
		return "", err
	}
	defer cleanup()
	out, stderr, err := d.run(ctx, BuildRunArgs(spec, envFile)...)
	if err != nil {
		return "", fmt.Errorf("docker run failed: %w (%s)", err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(out), nil
}

func (d *DockerCLI) StartContainer(ctx context.Context, id string) error {
	_, stderr, err := d.run(ctx, "start", id)
	if err != nil {
		return fmt.Errorf("docker start %s failed: %w (%s)", id, err, strings.TrimSpace(stderr))
	}
	return nil
}

func (d *DockerCLI) StopContainer(ctx context.Context, id string, timeout time.Duration) error {
	secs := int(timeout.Seconds())
	if secs <= 0 {
		secs = 10
	}
	_, stderr, err := d.run(ctx, "stop", "-t", strconv.Itoa(secs), id)
	if err != nil {
		return fmt.Errorf("docker stop %s failed: %w (%s)", id, err, strings.TrimSpace(stderr))
	}
	return nil
}

func (d *DockerCLI) RemoveContainer(ctx context.Context, id string, force bool) error {
	args := []string{"rm"}
	if force {
		args = append(args, "-f")
	}
	args = append(args, id)
	_, stderr, err := d.run(ctx, args...)
	if err != nil {
		return fmt.Errorf("docker rm %s failed: %w (%s)", id, err, strings.TrimSpace(stderr))
	}
	return nil
}

func (d *DockerCLI) InspectContainer(ctx context.Context, id string) (*ContainerInfo, error) {
	out, stderr, err := d.run(ctx, "inspect", "--format", "{{json .State}}", id)
	if err != nil {
		return nil, fmt.Errorf("docker inspect %s failed: %w (%s)", id, err, strings.TrimSpace(stderr))
	}
	var state struct {
		Running  bool   `json:"Running"`
		Status   string `json:"Status"`
		ExitCode int    `json:"ExitCode"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &state); err != nil {
		return nil, fmt.Errorf("parse docker inspect output: %w", err)
	}
	return &ContainerInfo{
		ID:       id,
		Running:  state.Running,
		Status:   state.Status,
		ExitCode: state.ExitCode,
	}, nil
}

func (d *DockerCLI) Exec(ctx context.Context, id string, cmd []string, env map[string]string, detach bool) (*ExecResult, error) {
	args := []string{"exec"}
	if detach {
		args = append(args, "-d")
	}
	envFile, cleanup, err := writeEnvFile(env)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if envFile != "" {
		args = append(args, "--env-file", envFile)
	}
	args = append(args, id)
	args = append(args, cmd...)

	c := exec.CommandContext(ctx, d.Binary, args...)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err = c.Run()
	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			return nil, fmt.Errorf("docker exec %s: %w", id, err)
		}
	}
	return &ExecResult{
		ExitCode: exitCode,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
	}, err
}

func (d *DockerCLI) Logs(ctx context.Context, id string, tail int) (string, error) {
	args := []string{"logs"}
	if tail > 0 {
		args = append(args, "--tail", strconv.Itoa(tail))
	}
	args = append(args, id)
	out, stderr, err := d.run(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("docker logs %s failed: %w (%s)", id, err, strings.TrimSpace(stderr))
	}
	return out + stderr, nil
}

func (d *DockerCLI) run(ctx context.Context, args ...string) (string, string, error) {
	c := exec.CommandContext(ctx, d.Binary, args...)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	return stdout.String(), stderr.String(), err
}
