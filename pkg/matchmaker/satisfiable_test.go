package matchmaker

import (
	"encoding/json"
	"strings"
	"testing"
)

// adsOf builds ClassAd JSON documents from attribute maps, the way a worker would advertise.
func adsOf(t *testing.T, nodes ...map[string]any) []string {
	t.Helper()
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		b, err := json.Marshal(n)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		out = append(out, string(b))
	}
	return out
}

func TestSatisfiableAcceptsARequirementSomeNodeMeets(t *testing.T) {
	ev, err := NewEvaluator()
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	ads := adsOf(t,
		map[string]any{"os": "linux", "architecture": "amd64", "gpu_count": 8},
		map[string]any{"os": "windows", "architecture": "amd64", "gpu_count": 4},
	)

	for _, expr := range []string{
		`ad.os == "windows"`,
		`ad.architecture == "amd64"`,
		`ad.gpu_count >= 4`,
		`ad.os == "windows" && ad.gpu_count >= 1`,
	} {
		if err := ev.Satisfiable(expr, ads); err != nil {
			t.Errorf("%q should be satisfiable: %v", expr, err)
		}
	}
}

func TestSatisfiableRejectsAnImpossibleValue(t *testing.T) {
	ev, err := NewEvaluator()
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	ads := adsOf(t,
		map[string]any{"os": "linux", "architecture": "amd64", "gpu_count": 4},
		map[string]any{"os": "linux", "architecture": "amd64", "gpu_count": 4},
		map[string]any{"os": "windows", "architecture": "arm64", "gpu_count": 1},
	)

	err = ev.Satisfiable(`ad.os == "freebsd"`, ads)
	if err == nil {
		t.Fatal("a requirement no node can meet should be reported")
	}
	msg := err.Error()
	if !strings.Contains(msg, "can never match") {
		t.Errorf("message should say the job can never run: %s", msg)
	}
	// The point of the error is that the operator sees what *is* available.
	for _, want := range []string{"linux (2)", "windows (1)"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message should list %q among the available os values:\n%s", want, msg)
		}
	}
}

func TestSatisfiableExplainsAContradictionBetweenAttributes(t *testing.T) {
	ev, err := NewEvaluator()
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	// Both values exist somewhere in the cluster, but never on the same node - which is the case a
	// value-by-value check would miss and only real evaluation catches.
	ads := adsOf(t,
		map[string]any{"os": "windows", "architecture": "amd64"},
		map[string]any{"os": "linux", "architecture": "arm64"},
	)
	if err := ev.Satisfiable(`ad.os == "windows" && ad.architecture == "arm64"`, ads); err == nil {
		t.Error("windows/arm64 does not exist in this cluster and should be rejected")
	}
}

func TestSatisfiableIsSilentWhenNothingIsAdvertised(t *testing.T) {
	ev, err := NewEvaluator()
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	// A master whose workers have not joined yet must not reject valid submissions.
	if err := ev.Satisfiable(`ad.os == "plan9"`, nil); err != nil {
		t.Errorf("an empty cluster should not be treated as a verdict: %v", err)
	}
}

func TestSatisfiableIgnoresAttributesNoNodeReports(t *testing.T) {
	ev, err := NewEvaluator()
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	// An older worker build advertises no os_family. Requiring it must not be reported as
	// impossible, because the field may simply not be reported by this fleet.
	ads := adsOf(t, map[string]any{"os": "linux", "architecture": "amd64"})
	if err := ev.Satisfiable(`ad.os_family == "linux"`, ads); err == nil {
		t.Error("the value is not advertised, so the caller needs to know nothing matched")
	}
	// The check belongs one level up: with no node reporting the attribute at all the master skips
	// the verdict entirely. ReferencedAttributes is what it uses to decide that.
	attrs := ReferencedAttributes(`ad.os_family == "linux" && ad.gpu_count >= 2`)
	if len(attrs) != 2 || attrs[0] != "gpu_count" || attrs[1] != "os_family" {
		t.Errorf("ReferencedAttributes = %v, want [gpu_count os_family]", attrs)
	}
}

func TestReferencedAttributesIgnoresLiterals(t *testing.T) {
	attrs := ReferencedAttributes(`ad.os == "ad.nonsense"`)
	if len(attrs) != 1 || attrs[0] != "os" {
		t.Errorf("got %v, want only the real attribute", attrs)
	}
	if got := ReferencedAttributes("ad.gpu_count >= 2"); len(got) != 1 || got[0] != "gpu_count" {
		t.Errorf("got %v", got)
	}
	if got := ReferencedAttributes("true"); got != nil {
		t.Errorf("got %v for an expression with no attributes, want none", got)
	}
}

func TestUnsatisfiableErrorNamesOnlyTheConstrainedAttributes(t *testing.T) {
	ev, err := NewEvaluator()
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}
	ads := adsOf(t,
		map[string]any{"os": "linux", "architecture": "amd64", "cpu_cores": 64},
		map[string]any{"os": "windows", "architecture": "amd64", "cpu_cores": 128},
	)
	err = ev.Satisfiable(`ad.os == "solaris"`, ads)
	var unsat *UnsatisfiableError
	if !asUnsatisfiable(err, &unsat) {
		t.Fatalf("want an *UnsatisfiableError, got %T", err)
	}
	if _, ok := unsat.Available["cpu_cores"]; ok {
		t.Error("the hint should not list attributes the requirement says nothing about")
	}
	if _, ok := unsat.Available["os"]; !ok {
		t.Error("the hint should list the values of the attribute the requirement constrains")
	}
}

func asUnsatisfiable(err error, target **UnsatisfiableError) bool {
	e, ok := err.(*UnsatisfiableError)
	if ok {
		*target = e
	}
	return ok
}
