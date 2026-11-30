package cli

import (
	"fmt"
	"strings"
)

// Placement flags exist because "run this on the Windows box" is the single most common thing a
// mixed-OS cluster needs to say, and making people write `ad.os == "windows" && ad.architecture ==
// "amd64"` by hand is how jobs end up with a typo'd requirement that silently matches nothing and
// sits QUEUED forever.
//
// The flags compile into the same CEL expression a user would have written, so nothing new is added
// to the wire format or the scheduler: the requirement a job carries is still one CEL string.
const (
	// celOSAttribute is the ClassAd key holding runtime.GOOS.
	celOSAttribute = "ad.os"
	// celArchAttribute is the ClassAd key holding runtime.GOARCH.
	celArchAttribute = "ad.architecture"
)

// composeRequirement merges the positional CEL expression with --os/--arch/--platform into the single
// requirement the job is submitted with.
//
// It refuses a mix of flags and hand-written os/architecture clauses rather than ANDing them
// together: `--os windows` plus `ad.os == "linux"` in the expression is contradictory, and silently
// submitting an unsatisfiable requirement is exactly the failure the flags exist to prevent.
func composeRequirement(expr, os, arch, platform string) (string, error) {
	expr = strings.TrimSpace(expr)
	os = strings.TrimSpace(os)
	arch = strings.TrimSpace(arch)
	platform = strings.TrimSpace(platform)

	if platform != "" {
		pOS, pArch, err := splitPlatform(platform)
		if err != nil {
			return "", err
		}
		// --platform is the shorthand, so an explicit flag wins only if it agrees. Checking for a
		// conflict rather than letting one silently override the other keeps a script that passes
		// both honest about what it asked for.
		if os != "" && os != pOS {
			return "", fmt.Errorf("--platform %q says os %q but --os says %q; pass one or the other", platform, pOS, os)
		}
		if arch != "" && arch != pArch {
			return "", fmt.Errorf("--platform %q says arch %q but --arch says %q; pass one or the other", platform, pArch, arch)
		}
		os, arch = pOS, pArch
	}

	if os == "" && arch == "" {
		if expr == "" {
			return "", nil
		}
		return expr, nil
	}

	if mentionsPlacement(expr) {
		return "", fmt.Errorf("--os/--arch/--platform cannot be combined with a requirement that already " +
			"constrains ad.os or ad.architecture\n" +
			"       Express the whole requirement as CEL, or use only the flags")
	}

	clauses := make([]string, 0, 2)
	if os != "" {
		clauses = append(clauses, fmt.Sprintf("%s == %s", celOSAttribute, quoteCEL(os)))
	}
	if arch != "" {
		clauses = append(clauses, fmt.Sprintf("%s == %s", celArchAttribute, quoteCEL(arch)))
	}
	placement := strings.Join(clauses, " && ")
	if expr == "" || expr == "true" {
		// `tasch jobs submit "" "cmd" --os windows` passes an empty requirement. Spelling the result
		// `(true) && ad.os == "windows"` would store it in the job and show it to everyone reading
		// the queue, where `ad.os == "windows"` says the same thing.
		return placement, nil
	}
	// Parenthesise the user's expression: without them, `a || b && ad.os == "windows"` binds the
	// placement clause to b only, so the job could still land on a Linux node.
	return "(" + expr + ") && " + placement, nil
}

// splitPlatform parses the GOOS/GOARCH form used by --platform and by `go build`.
func splitPlatform(platform string) (string, string, error) {
	osName, archName, ok := strings.Cut(platform, "/")
	if !ok || strings.TrimSpace(osName) == "" || strings.TrimSpace(archName) == "" {
		return "", "", fmt.Errorf("invalid --platform %q: expected os/arch, e.g. windows/amd64, linux/arm64", platform)
	}
	if strings.Contains(archName, "/") {
		return "", "", fmt.Errorf("invalid --platform %q: expected os/arch with a single slash", platform)
	}
	return strings.TrimSpace(osName), strings.TrimSpace(archName), nil
}

// mentionsPlacement reports whether an expression constrains os or architecture itself.
//
// It looks for the attribute names rather than parsing the AST, because the only question being asked
// is "did the user already say this?" - a false positive here produces a clear error message, whereas a
// false negative would submit a self-contradictory requirement.
func mentionsPlacement(expr string) bool {
	for _, tok := range []string{"ad.os", "ad.architecture", "ad.platform", "ad.os_family"} {
		if strings.Contains(expr, tok) {
			return true
		}
	}
	return false
}

// quoteCEL renders a value as a CEL string literal.
func quoteCEL(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
