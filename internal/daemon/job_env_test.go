package daemon

import (
	"slices"
	"strings"
	"testing"
)

// TestJobEnvironmentDropsTheWorkersOwn is the regression test for jobs inheriting the worker's
// whole environment, which includes the token it authenticates to the master with and whatever else
// an operator put in the unit file.
func TestJobEnvironmentDropsTheWorkersOwn(t *testing.T) {
	host := []string{
		"PATH=/usr/bin", "LANG=C.UTF-8", "TASCH_AUTH_TOKEN=worker-secret",
		"AWS_SECRET_ACCESS_KEY=cloud-secret", "HF_HOME=/models", "SITE_A=1", "SITE_B=2",
	}
	env := jobEnvironment(host, []string{"HF_HOME", "SITE_*", "TASCH_AUTH_TOKEN", "*TOKEN"},
		map[string]string{"SEED": "7", "LANG": "de_DE.UTF-8"})

	for _, want := range []string{"PATH=/usr/bin", "HF_HOME=/models", "SITE_A=1", "SITE_B=2", "SEED=7", "LANG=de_DE.UTF-8"} {
		if !slices.Contains(env, want) {
			t.Errorf("the job is missing %s", want)
		}
	}
	joined := strings.Join(env, "\n")
	for _, secret := range []string{"worker-secret", "cloud-secret"} {
		if strings.Contains(joined, secret) {
			t.Errorf("the job can read %s", secret)
		}
	}
	if slices.Contains(env, "LANG=C.UTF-8") {
		t.Error("the worker's LANG was kept next to the job's own")
	}
}

// TestPassEnvWildcardNeverCoversTaschVariables: "*" restores the old inheritance for an operator
// who needs it, but not the worker's credential.
func TestPassEnvWildcardNeverCoversTaschVariables(t *testing.T) {
	env := jobEnvironment([]string{"ANY=1", "TASCH_AUTH_TOKEN=s", "tasch_auth_token=s"}, []string{"*"},
		map[string]string{"TASCH_SHELL": "bash"})
	if !slices.Contains(env, "ANY=1") {
		t.Error(`"*" did not pass an ordinary variable`)
	}
	if !slices.Contains(env, "TASCH_SHELL=bash") {
		t.Error("the job's own TASCH_SHELL pin was dropped")
	}
	for _, kv := range env {
		if strings.EqualFold(strings.SplitN(kv, "=", 2)[0], "TASCH_AUTH_TOKEN") {
			t.Errorf("%q reached the job", kv)
		}
	}
}
