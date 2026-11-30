package cli

import (
	"strings"
	"testing"
)

func TestComposeRequirementFromFlags(t *testing.T) {
	cases := []struct {
		name                           string
		expr, os, arch, platform, want string
	}{
		{name: "nothing given", want: ""},
		{name: "expression only", expr: "ad.gpu_count >= 2", want: "ad.gpu_count >= 2"},
		{name: "empty expression with flags", expr: "", os: "windows", want: `ad.os == "windows"`},
		{name: "true expression with flags", expr: "true", os: "windows", want: `ad.os == "windows"`},
		{name: "os only", os: "windows", want: `ad.os == "windows"`},
		{name: "arch only", arch: "arm64", want: `ad.architecture == "arm64"`},
		{name: "both flags", os: "windows", arch: "amd64", want: `ad.os == "windows" && ad.architecture == "amd64"`},
		{name: "platform expands", platform: "linux/arm64", want: `ad.os == "linux" && ad.architecture == "arm64"`},
		{
			name: "expression and flags", expr: "ad.gpu_count >= 2", os: "windows",
			want: `(ad.gpu_count >= 2) && ad.os == "windows"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := composeRequirement(tc.expr, tc.os, tc.arch, tc.platform)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestComposeRequirementParenthesisesTheExpression(t *testing.T) {
	// Without the parentheses, `a || b && ad.os == ...` binds the placement clause to b alone, so
	// a job asking for Windows could still be dispatched to a Linux node.
	got, err := composeRequirement(`ad.gpu_count >= 4 || ad.cpu_cores >= 64`, "windows", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(got, "(") {
		t.Errorf("expression was not grouped: %s", got)
	}
}

func TestComposeRequirementRejectsContradictions(t *testing.T) {
	cases := []struct {
		name                             string
		expr, os, arch, platform, substr string
	}{
		{
			name: "flags plus hand-written os", expr: `ad.os == "linux"`, os: "windows",
			substr: "cannot be combined",
		},
		{
			name: "flags plus hand-written architecture", expr: `ad.architecture == "arm64"`, arch: "amd64",
			substr: "cannot be combined",
		},
		{
			name: "platform disagrees with os", platform: "linux/amd64", os: "windows",
			substr: "pass one or the other",
		},
		{
			name: "platform disagrees with arch", platform: "linux/amd64", arch: "arm64",
			substr: "pass one or the other",
		},
		{name: "platform missing arch", platform: "windows", substr: "expected os/arch"},
		{name: "platform missing os", platform: "/amd64", substr: "expected os/arch"},
		{name: "platform with extra part", platform: "a/b/c", substr: "single slash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := composeRequirement(tc.expr, tc.os, tc.arch, tc.platform)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.substr) {
				t.Errorf("error %q does not mention %q", err, tc.substr)
			}
		})
	}
}

func TestComposeRequirementQuotesValues(t *testing.T) {
	got, err := composeRequirement("", `win"dows`, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != `ad.os == "win\"dows"` {
		t.Errorf("got %q, want the quote escaped", got)
	}
}

func TestComposeRequirementAgreesWithPlatform(t *testing.T) {
	got, err := composeRequirement("", "windows", "amd64", "windows/amd64")
	if err != nil {
		t.Fatalf("consistent flags should be accepted: %v", err)
	}
	if got != `ad.os == "windows" && ad.architecture == "amd64"` {
		t.Errorf("got %q", got)
	}
}

func TestSplitPlatform(t *testing.T) {
	osName, arch, err := splitPlatform("windows/arm64")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if osName != "windows" || arch != "arm64" {
		t.Errorf("got %q/%q, want windows/arm64", osName, arch)
	}
}
