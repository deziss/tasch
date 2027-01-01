//go:build helm

// Package helm checks what the chart in deploy/helm/tasch renders. It needs `helm` on PATH and runs
// nothing against a cluster: deploy/helm/check.sh is how CI runs it.
package helm

import (
	"bytes"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deziss/tasch/internal/config"
	"gopkg.in/yaml.v3"
)

const chart = "../../deploy/helm/tasch"

type object = map[string]any

// render runs `helm template` with the base values every install needs, then extra.
func render(extra ...string) ([]object, string, error) {
	args := append([]string{"template", "rel", chart, "--namespace", "ns", "--kube-version", "1.36.0",
		"-f", chart + "/ci/base.yaml"}, extra...)
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("helm", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, stderr.String(), err
	}
	var objects []object
	dec := yaml.NewDecoder(bytes.NewReader(stdout.Bytes()))
	for {
		var o object
		if err := dec.Decode(&o); err == io.EOF {
			return objects, stdout.String(), nil
		} else if err != nil {
			return nil, stdout.String(), err
		}
		if o != nil {
			objects = append(objects, o)
		}
	}
}

func mustRender(t *testing.T, extra ...string) []object {
	t.Helper()
	objects, out, err := render(extra...)
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", extra, err, out)
	}
	return objects
}

// get walks maps by key and returns nil where the path ends early.
func get(v any, path ...string) any {
	for _, k := range path {
		m, ok := v.(object)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func list(v any) []any { l, _ := v.([]any); return l }

func find(t *testing.T, objects []object, kind, name string) object {
	t.Helper()
	for _, o := range objects {
		if o["kind"] == kind && get(o, "metadata", "name") == name {
			return o
		}
	}
	t.Fatalf("no %s named %s", kind, name)
	return nil
}

func master(t *testing.T, o []object) object { return find(t, o, "StatefulSet", "rel-tasch-master") }
func worker(t *testing.T, o []object) object { return find(t, o, "DaemonSet", "rel-tasch-worker") }

func podSpec(workload object) object { return get(workload, "spec", "template", "spec").(object) }

func mainContainer(workload object) object { return list(podSpec(workload)["containers"])[0].(object) }

// Nothing the chart can be told to do may produce a privileged pod or hand it the host.
func assertNeverPrivileged(t *testing.T, objects []object) {
	t.Helper()
	for _, o := range objects {
		if o["kind"] != "StatefulSet" && o["kind"] != "DaemonSet" {
			continue
		}
		name := get(o, "metadata", "name")
		spec := podSpec(o)
		for _, k := range []string{"hostNetwork", "hostPID", "hostIPC"} {
			if spec[k] == true {
				t.Errorf("%s: %s is set", name, k)
			}
		}
		for _, v := range list(spec["volumes"]) {
			if get(v, "hostPath") != nil {
				t.Errorf("%s: hostPath volume", name)
			}
		}
		if spec["automountServiceAccountToken"] != false {
			t.Errorf("%s: the service account token is mounted", name)
		}
		for _, c := range append(list(spec["initContainers"]), list(spec["containers"])...) {
			sc := get(c, "securityContext")
			if get(sc, "privileged") != false {
				t.Errorf("%s: privileged is not set to false", name)
			}
			if get(sc, "allowPrivilegeEscalation") != false {
				t.Errorf("%s: privilege escalation is allowed", name)
			}
			if get(sc, "readOnlyRootFilesystem") != true {
				t.Errorf("%s: root filesystem is writable", name)
			}
			if d := list(get(sc, "capabilities", "drop")); len(d) != 1 || d[0] != "ALL" {
				t.Errorf("%s: capabilities are not all dropped: %v", name, d)
			}
			if get(c, "resources", "requests", "cpu") == nil || get(c, "resources", "requests", "memory") == nil {
				t.Errorf("%s: %v has no resource requests", name, get(c, "name"))
			}
		}
	}
}

// assertConfigsLoad puts every rendered config file through the same loader and checks the daemon
// uses, with the files it names replaced by local ones.
func assertConfigsLoad(t *testing.T, objects []object) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("gossip.key", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	write("principals.yaml", "principals:\n- {name: admin, token: a, role: admin}\n- {name: w, token: b, role: worker}\n")
	write("tls.crt", "")
	write("tls.key", "")
	write("ca.crt", "")
	local := strings.NewReplacer(
		"/etc/tasch/gossip/", dir+"/", "/etc/tasch/auth/", dir+"/", "/etc/tasch/tls/", dir+"/",
		"__NODE_NAME__", "node-1.example.internal")

	seen := 0
	for _, o := range objects {
		if o["kind"] != "ConfigMap" {
			continue
		}
		for key, v := range get(o, "data").(object) {
			if !strings.HasSuffix(key, ".yaml") {
				continue
			}
			seen++
			cfg, err := config.LoadConfig(write("cfg.yaml", local.Replace(v.(string))))
			if err != nil {
				t.Fatalf("%s: %v", key, err)
			}
			if !cfg.TLS.Enabled {
				t.Errorf("%s: TLS is off", key)
			}
			if key == "client.yaml" {
				continue
			}
			if err := cfg.Validate(); err != nil {
				t.Errorf("%s: %v", key, err)
			}
			if cfg.Gossip.KeyFile == "" {
				t.Errorf("%s: gossip is not encrypted", key)
			}
			if _, err := cfg.GossipKey(); err != nil {
				t.Errorf("%s: %v", key, err)
			}
			if cfg.Role == "master" && (!cfg.Auth.Enabled || cfg.Auth.PrincipalsFile == "") {
				t.Errorf("%s: login is off", key)
			}
			if cfg.ClientToken != "" {
				t.Errorf("%s: a token is written into the config", key)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no config files rendered")
	}
}

func TestDefaultsAreSecure(t *testing.T) {
	objects := mustRender(t)
	assertNeverPrivileged(t, objects)
	assertConfigsLoad(t, objects)

	for _, o := range objects {
		if o["kind"] == "Secret" {
			t.Errorf("the chart renders a Secret: %v", get(o, "metadata", "name"))
		}
	}
	m, w := master(t, objects), worker(t, objects)
	for _, workload := range []object{m, w} {
		spec := podSpec(workload)
		if spec["hostUsers"] != false {
			t.Errorf("no user namespace: hostUsers is %v", spec["hostUsers"])
		}
		if got := get(spec, "securityContext", "seccompProfile", "type"); got != "RuntimeDefault" {
			t.Errorf("seccomp profile %v", got)
		}
		if get(spec, "securityContext", "runAsNonRoot") != true {
			t.Errorf("may run as root")
		}
		c := mainContainer(workload)
		if get(c, "securityContext", "capabilities", "add") != nil || get(c, "securityContext", "procMount") != nil ||
			get(c, "securityContext", "appArmorProfile") != nil || get(c, "securityContext", "cgroupOptions") != nil {
			t.Errorf("the default pod is relaxed: %v", c["securityContext"])
		}
		if get(c, "livenessProbe", "httpGet", "path") != "/health" || get(c, "readinessProbe", "httpGet", "path") != "/ready" {
			t.Errorf("probes do not use /health and /ready")
		}
	}
	if podSpec(m)["serviceAccountName"] == podSpec(w)["serviceAccountName"] {
		t.Errorf("master and worker share a service account")
	}
	if get(m, "spec", "replicas") != 1 {
		t.Errorf("replicas %v", get(m, "spec", "replicas"))
	}
	if len(list(get(m, "spec", "volumeClaimTemplates"))) != 1 {
		t.Errorf("the master has no persistent volume")
	}
	// A worker restart kills its jobs, so an upgrade must not do it unasked.
	if got := get(w, "spec", "updateStrategy", "type"); got != "OnDelete" {
		t.Errorf("worker update strategy %v", got)
	}
	// Workers hold no principal list: it has every token, the admin's included.
	for _, v := range list(podSpec(w)["volumes"]) {
		if get(v, "secret", "secretName") == "tasch-principals" {
			t.Errorf("the worker mounts the principal list")
		}
	}
	for _, c := range []object{mainContainer(m), mainContainer(w)} {
		for _, e := range list(c["env"]) {
			if get(e, "name") == "TASCH_AUTH_TOKEN" && get(e, "valueFrom", "secretKeyRef") == nil {
				t.Errorf("token given as a plain value")
			}
		}
	}
	for _, name := range []string{"rel-tasch-master", "rel-tasch-worker"} {
		find(t, objects, "NetworkPolicy", name)
		if find(t, objects, "ServiceAccount", name)["automountServiceAccountToken"] != false {
			t.Errorf("%s: service account mounts its token", name)
		}
	}
	for _, o := range objects {
		if o["kind"] == "ServiceMonitor" || o["kind"] == "PodDisruptionBudget" || o["kind"] == "Certificate" {
			t.Errorf("%v rendered without being asked for", o["kind"])
		}
	}
}

func TestRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"several masters", []string{"--set", "master.replicas=3"}, "one master"},
		{"no principals", []string{"--set", "auth.principalsSecret.name="}, "auth.principalsSecret.name"},
		{"no worker token", []string{"--set", "auth.workerTokenSecret.name="}, "auth.workerTokenSecret.name"},
		{"no gossip key", []string{"--set", "gossip.secret.name="}, "gossip.secret.name"},
		{"no server certificate", []string{"--set", "tls.server.secretName="}, "tls.server.secretName"},
		{"no worker certificate", []string{"--set", "tls.worker.secretName="}, "tls.worker.secretName"},
		{"cert-manager without issuer", []string{"--set", "tls.certManager.enabled=true"}, "tls.certManager"},
		{"sandbox unacknowledged", []string{"--set", "worker.sandbox.mode=strict"}, "allowRelaxedPodSecurity"},
		{"limits unacknowledged", []string{"--set", "worker.jobLimits=cgroupOptions", "--kube-version", "1.38.0"}, "allowRelaxedPodSecurity"},
		{"sandbox without user namespace", []string{"--set", "worker.sandbox.mode=private",
			"--set", "worker.allowRelaxedPodSecurity=true", "--set", "worker.hostUsers=true"}, "hostUsers"},
		{"cgroupOptions on an old cluster", []string{"--set", "worker.jobLimits=cgroupOptions",
			"--set", "worker.allowRelaxedPodSecurity=true"}, "1.38"},
		{"runtime class limits without a class", []string{"--set", "worker.jobLimits=runtimeClass",
			"--set", "worker.allowRelaxedPodSecurity=true"}, "worker.runtimeClassName"},
		{"GPU on the Alpine image", []string{"--set", "worker.gpu.enabled=true"}, "nvidia-smi"},
		{"config that turns login off", []string{"--set", "master.extraConfig.auth.enabled=false"}, "auth"},
		{"config that turns TLS off", []string{"--set", "worker.extraConfig.tls.enabled=false"}, "tls"},
		{"misspelt value", []string{"--set", "worker.sandBox.mode=strict"}, "sandBox"},
		{"privileged", []string{"--set", "worker.privileged=true"}, "privileged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out, err := render(tc.args...)
			if err == nil {
				t.Fatalf("rendered, want a refusal naming %q", tc.want)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("refusal does not name %q:\n%s", tc.want, out)
			}
		})
	}
}

func TestSandboxModes(t *testing.T) {
	for mode, seccomp := range map[string]string{"private": "RuntimeDefault", "strict": "Unconfined"} {
		t.Run(mode, func(t *testing.T) {
			objects := mustRender(t, "--set", "worker.sandbox.mode="+mode, "--set", "worker.allowRelaxedPodSecurity=true")
			assertNeverPrivileged(t, objects)
			assertConfigsLoad(t, objects)
			w := worker(t, objects)
			spec, sc := podSpec(w), mainContainer(w)["securityContext"]
			if spec["hostUsers"] != false {
				t.Fatal("relaxed without a user namespace")
			}
			add := list(get(sc, "capabilities", "add"))
			if len(add) != 2 || add[0] != "SYS_ADMIN" || add[1] != "SETPCAP" {
				t.Errorf("added capabilities %v", add)
			}
			if get(sc, "procMount") != "Unmasked" || get(sc, "appArmorProfile", "type") != "Unconfined" {
				t.Errorf("security context %v", sc)
			}
			if got := get(sc, "seccompProfile", "type"); got != seccomp {
				t.Errorf("seccomp %v, want %s", got, seccomp)
			}
			// The master needs none of this.
			if get(mainContainer(master(t, objects)), "securityContext", "capabilities", "add") != nil {
				t.Error("the master was relaxed too")
			}
		})
	}
}

func TestOwnSeccompProfile(t *testing.T) {
	objects := mustRender(t, "--set", "worker.sandbox.mode=strict", "--set", "worker.allowRelaxedPodSecurity=true",
		"--set", "worker.seccompProfile.type=Localhost", "--set", "worker.seccompProfile.localhostProfile=tasch.json")
	sc := mainContainer(worker(t, objects))["securityContext"]
	if get(sc, "seccompProfile", "type") != "Localhost" || get(sc, "seccompProfile", "localhostProfile") != "tasch.json" {
		t.Errorf("seccomp %v", get(sc, "seccompProfile"))
	}
}

// Job limits need the worker to own its cgroup, which the runtime gives to root in the pod. Without a
// sandbox it needs no capability, but the default seccomp profile answers clone3 with ENOSYS, and
// every job would fail to start.
func TestJobLimits(t *testing.T) {
	objects := mustRender(t, "--kube-version", "1.38.0", "--set", "worker.jobLimits=cgroupOptions",
		"--set", "worker.allowRelaxedPodSecurity=true")
	assertNeverPrivileged(t, objects)
	sc := mainContainer(worker(t, objects))["securityContext"]
	if get(sc, "cgroupOptions", "mountMode") != "ReadWrite" || get(sc, "runAsUser") != 0 ||
		get(sc, "seccompProfile", "type") != "Unconfined" || get(sc, "capabilities", "add") != nil {
		t.Errorf("security context %v", sc)
	}

	objects = mustRender(t, "--set", "worker.jobLimits=runtimeClass", "--set", "worker.runtimeClassName=cgroup-rw",
		"--set", "worker.allowRelaxedPodSecurity=true")
	w := worker(t, objects)
	if podSpec(w)["runtimeClassName"] != "cgroup-rw" || get(mainContainer(w), "securityContext", "cgroupOptions") != nil {
		t.Errorf("runtime class not used as asked")
	}
}

func TestCombinations(t *testing.T) {
	files, err := filepath.Glob(chart + "/ci/*.yaml")
	if err != nil || len(files) < 5 {
		t.Fatalf("ci values: %v %v", files, err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			objects := mustRender(t, "-f", f, "--kube-version", "1.38.0")
			assertNeverPrivileged(t, objects)
			assertConfigsLoad(t, objects)
		})
	}
	for _, args := range [][]string{
		{"--set", "worker.enabled=false"},
		{"--set", "networkPolicy.enabled=false"},
		{"--set", "worker.hostUsers=true", "--set", "master.hostUsers=true"},
		{"--set", "fullnameOverride=" + strings.Repeat("x", 63)},
		{"--set", "image.digest=sha256:" + strings.Repeat("a", 64)},
	} {
		objects := mustRender(t, args...)
		assertNeverPrivileged(t, objects)
		assertConfigsLoad(t, objects)
		for _, o := range objects {
			if name := get(o, "metadata", "name").(string); len(name) > 63 {
				t.Errorf("%v: name %q is over 63 characters", args, name)
			}
		}
	}
}

func TestCertManager(t *testing.T) {
	objects := mustRender(t, "--set", "tls.certManager.enabled=true", "--set", "tls.certManager.selfSigned=true",
		"--set", "tls.server.secretName=", "--set", "tls.worker.secretName=")
	server := find(t, objects, "Certificate", "rel-tasch-server")
	names := list(get(server, "spec", "dnsNames"))
	for _, want := range []string{"rel-tasch-master.ns.svc", "rel-tasch-master-headless.ns.svc", "localhost"} {
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Errorf("server certificate lacks %s: %v", want, names)
		}
	}
	client := find(t, objects, "Certificate", "rel-tasch-worker")
	if u := list(get(client, "spec", "usages")); len(u) == 0 || u[len(u)-1] != "client auth" {
		t.Errorf("worker certificate usages %v", u)
	}
}

func TestOptionalObjects(t *testing.T) {
	objects := mustRender(t, "--set", "serviceMonitor.enabled=true", "--set", "master.podDisruptionBudget.enabled=true")
	find(t, objects, "ServiceMonitor", "rel-tasch-master")
	find(t, objects, "ServiceMonitor", "rel-tasch-worker")
	find(t, objects, "PodDisruptionBudget", "rel-tasch-master")
}

func TestVersionMatches(t *testing.T) {
	want, err := os.ReadFile("../../VERSION")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(chart + "/Chart.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(data, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.AppVersion != strings.TrimSpace(string(want)) {
		t.Errorf("appVersion %q, VERSION %q", meta.AppVersion, strings.TrimSpace(string(want)))
	}
}
