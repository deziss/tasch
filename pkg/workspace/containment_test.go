package workspace

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// fakeDocker records the arguments of each call and the env file it was given, which is gone by
// the time the call returns.
func fakeDocker(t *testing.T) (cli *DockerCLI, args func() string, envFile func() string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the stand-in for docker is a shell script")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$@" > ` + dir + `/args
while [ $# -gt 0 ]; do
  if [ "$1" = --env-file ]; then cat "$2" > ` + dir + `/env; stat -c %a "$2" > ` + dir + `/mode; echo "$2" > ` + dir + `/path; fi
  shift
done
`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	read := func(name string) func() string {
		return func() string {
			b, _ := os.ReadFile(filepath.Join(dir, name))
			return string(b)
		}
	}
	t.Cleanup(func() {
		if mode := strings.TrimSpace(read("mode")()); mode != "" && mode != "600" {
			t.Errorf("env file had mode %s, want 600", mode)
		}
		if p := strings.TrimSpace(read("path")()); p != "" {
			if _, err := os.Stat(p); !os.IsNotExist(err) {
				t.Errorf("env file %s was left behind", p)
			}
		}
	})
	return NewDockerCLI(bin), read("args"), read("env")
}

// Arguments are readable by every user on the host through ps.
func TestEnvironmentIsNotPassedAsArguments(t *testing.T) {
	env := map[string]string{"HF_TOKEN": "s3cret", "A": "1"}
	t.Run("run", func(t *testing.T) {
		cli, args, file := fakeDocker(t)
		if _, err := cli.RunContainer(context.Background(), RunSpec{Name: "n", Image: "i", Env: env}); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(args(), "s3cret") {
			t.Error("the secret is in docker's arguments")
		}
		if file() != "A=1\nHF_TOKEN=s3cret\n" {
			t.Errorf("env file = %q", file())
		}
	})
	t.Run("exec", func(t *testing.T) {
		cli, args, file := fakeDocker(t)
		if _, err := cli.Exec(context.Background(), "c", []string{"true"}, env, false); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(args(), "s3cret") {
			t.Error("the secret is in docker's arguments")
		}
		if !strings.Contains(file(), "HF_TOKEN=s3cret") {
			t.Errorf("env file = %q", file())
		}
	})
}

// An env file is line-based, so a newline in a value would define another variable, including the
// reserved ones.
func TestEnvironmentValuesCannotContainNewlines(t *testing.T) {
	if err := ValidateEnvMap(map[string]string{"A": "1\nLD_PRELOAD=/evil.so"}); err == nil {
		t.Error("ValidateEnvMap accepted a newline")
	}
	cli, _, _ := fakeDocker(t)
	_, err := cli.RunContainer(context.Background(), RunSpec{Name: "n", Image: "i", Env: map[string]string{"A": "1\nB=2"}})
	if err == nil {
		t.Error("RunContainer accepted a newline")
	}
}

func TestContainersRunWithReducedPrivileges(t *testing.T) {
	cli, args, _ := fakeDocker(t)
	_, err := cli.RunContainer(context.Background(), RunSpec{Name: "n", Image: "i",
		Ports: []PortMapping{{HostIP: "127.0.0.1", HostPort: 8888, ContainerPort: 8888}, {HostIP: "::1", HostPort: 9, ContainerPort: 9}}})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(args()), "\n")
	for _, want := range [][2]string{
		{"--cap-drop", "ALL"},
		{"--security-opt", "no-new-privileges"},
		{"--pids-limit", "4096"},
		{"-p", "127.0.0.1:8888:8888/tcp"},
		{"-p", "[::1]:9:9/tcp"},
	} {
		found := false
		for i := 0; i+1 < len(got); i++ {
			found = found || (got[i] == want[0] && got[i+1] == want[1])
		}
		if !found {
			t.Errorf("docker run is missing %s %s: %v", want[0], want[1], got)
		}
	}
	for _, unwanted := range []string{"NET_RAW", "MKNOD", "SYS_ADMIN", "--privileged"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("docker run grants %s", unwanted)
		}
	}
}

func newContainedManager(t *testing.T, cfg ManagerConfig) (*Manager, *mockRuntime) {
	t.Helper()
	homes, err := NewHomeManager(filepath.Join(t.TempDir(), "homes"))
	if err != nil {
		t.Fatal(err)
	}
	rt := newMockRuntime()
	m, err := NewManager(cfg, NewImageCatalog(nil, "base", true), homes, rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return m, rt
}

// Ports were published on every interface whatever host_address said.
func TestPortsArePublishedOnlyOnTheHostAddress(t *testing.T) {
	m, rt := newContainedManager(t, ManagerConfig{HostAddress: "10.0.0.5"})
	ws, err := m.Create(context.Background(), CreateRequest{Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	ports := rt.containers[ws.ContainerID].Ports
	if len(ports) == 0 {
		t.Fatal("no ports were published")
	}
	for _, p := range ports {
		if p.HostIP != "10.0.0.5" {
			t.Errorf("port %d is published on %q, want 10.0.0.5", p.HostPort, p.HostIP)
		}
	}
}

func TestCreateRejectsSizesOutOfRange(t *testing.T) {
	m, rt := newContainedManager(t, ManagerConfig{MaxGPUs: 1, MaxCPUs: 4, MaxMemoryMB: 8192})
	for name, req := range map[string]CreateRequest{
		"negative gpus":   {GPUs: -1},
		"negative cpus":   {CPUs: -1},
		"negative memory": {MemoryMB: -1},
		"negative ttl":    {TTLSeconds: -1},
		"negative idle":   {IdleTimeoutSeconds: -1},
		"gpus":            {GPUs: 2},
		"cpus":            {CPUs: 5},
		"memory":          {MemoryMB: 8193},
		"tiny memory":     {MemoryMB: 1},
		"endless ttl":     {TTLSeconds: 1 << 40},
	} {
		req.Owner = "alice"
		if _, err := m.Create(context.Background(), req); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if len(rt.containers) != 0 {
		t.Errorf("%d containers were started", len(rt.containers))
	}
}

// Leaving a size out of a request for a custom image used to mean no limit at all.
func TestEveryContainerHasCPUAndMemoryLimits(t *testing.T) {
	m, rt := newContainedManager(t, ManagerConfig{})
	ws, err := m.Create(context.Background(), CreateRequest{Owner: "alice", Image: "example.com/custom:1"})
	if err != nil {
		t.Fatal(err)
	}
	if spec := rt.containers[ws.ContainerID]; spec.CPUs <= 0 || spec.MemoryMB <= 0 {
		t.Errorf("cpus = %d, memory = %d MB; want limits", spec.CPUs, spec.MemoryMB)
	}
}

func TestListingsHideCredentials(t *testing.T) {
	m, rt := newContainedManager(t, ManagerConfig{})
	ws, err := m.Create(context.Background(), CreateRequest{Owner: "alice", EnableJupyter: true, EnableVSCode: true,
		Env: map[string]string{"HF_TOKEN": "s3cret"}})
	if err != nil {
		t.Fatal(err)
	}
	if ws.Jupyter.Token == "" {
		t.Fatal("the creator was not given the token")
	}
	for _, listed := range m.List("") {
		if listed.Env != nil || listed.Jupyter.Token != "" || listed.VSCode.Token != "" ||
			strings.Contains(listed.Jupyter.URL, ws.Jupyter.Token) {
			t.Errorf("listing reveals credentials: %+v %+v %+v", listed.Env, listed.Jupyter, listed.VSCode)
		}
	}
	for _, call := range rt.execCalls {
		if strings.Contains(strings.Join(call, " "), ws.Jupyter.Token) {
			t.Errorf("the Jupyter token is in a command line: %v", call)
		}
	}
}

// TestRealContainer checks the flags against a real Docker daemon, which a stand-in cannot. Set
// TASCH_TEST_DOCKER_IMAGE to a local image that has sh and sleep.
func TestRealContainer(t *testing.T) {
	image := os.Getenv("TASCH_TEST_DOCKER_IMAGE")
	if image == "" {
		t.Skip("TASCH_TEST_DOCKER_IMAGE is not set")
	}
	ctx := context.Background()
	cli := NewDockerCLI("")
	home := t.TempDir()
	id, err := cli.RunContainer(ctx, RunSpec{
		Name: "tasch-test-" + strconv.Itoa(os.Getpid()), Image: image, CPUs: 1, MemoryMB: 128,
		Env:    map[string]string{"GREETING": `a "b" $c #d`},
		Mounts: []MountSpec{{HostPath: home, ContainerPath: "/workspace"}},
		Ports:  []PortMapping{{HostIP: "127.0.0.1", HostPort: 18888, ContainerPort: 18888}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.RemoveContainer(ctx, id, true) })

	res, err := cli.Exec(ctx, id, []string{"sh", "-c",
		`echo "$GREETING/$EXTRA"; grep -E '^(NoNewPrivs|CapBnd)' /proc/self/status; touch /workspace/f && chown 1000 /workspace/f && chown 0 /workspace/f && echo writable`},
		map[string]string{"EXTRA": "x"}, false)
	if err != nil {
		t.Fatalf("%v: %+v", err, res)
	}
	t.Log(res.Stdout)
	// CapBnd cb = CHOWN, DAC_OVERRIDE, FOWNER, SETGID, SETUID.
	for _, want := range []string{`a "b" $c #d/x`, "NoNewPrivs:\t1", "CapBnd:\t00000000000000cb", "writable"} {
		if !strings.Contains(res.Stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, res.Stdout)
		}
	}
}
