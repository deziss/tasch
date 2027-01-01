package workspace

import (
	"fmt"
	"regexp"
	"strings"
)

var validEnvKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// blockedEnvKeys are environment variables that must not be overridden by user input
// because they alter dynamic linker behavior or bypass workspace identity.
var blockedEnvKeys = map[string]bool{
	"LD_PRELOAD":            true,
	"LD_AUDIT":              true,
	"BASH_ENV":              true,
	"ENV":                   true,
	"TASCH_WORKSPACE_ID":    true,
	"TASCH_WORKSPACE_NAME":  true,
	"TASCH_USER":            true,
	"TASCH_WORKSPACE_OWNER": true,
}

// ValidateEnvMap checks that all keys are valid POSIX identifiers and not blocked.
func ValidateEnvMap(env map[string]string) error {
	for k, v := range env {
		if !validEnvKey.MatchString(k) {
			return fmt.Errorf("invalid environment variable name %q", k)
		}
		if blockedEnvKeys[strings.ToUpper(k)] {
			return fmt.Errorf("environment variable %q is reserved and cannot be overridden", k)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("environment variable %q contains a NUL byte or a line break", k)
		}
	}
	return nil
}

// ResolveEnv merges environment variables in precedence order:
// image defaults -> global defaults -> per-user config -> workspace request -> system vars.
func ResolveEnv(
	wsID, wsName, owner, containerHome, workDir string,
	imageDefaults, globalDefaults, userDefaults, requestEnv map[string]string,
) (map[string]string, error) {
	if err := ValidateEnvMap(userDefaults); err != nil {
		return nil, fmt.Errorf("user env: %w", err)
	}
	if err := ValidateEnvMap(requestEnv); err != nil {
		return nil, fmt.Errorf("workspace env: %w", err)
	}

	merged := make(map[string]string)
	for _, layer := range []map[string]string{imageDefaults, globalDefaults, userDefaults, requestEnv} {
		for k, v := range layer {
			if k == "" {
				continue
			}
			merged[k] = v
		}
	}

	// System-managed workspace identity variables always win.
	merged["HOME"] = containerHome
	merged["USER"] = owner
	merged["TASCH_USER"] = owner
	merged["TASCH_WORKSPACE_OWNER"] = owner
	merged["TASCH_WORKSPACE_ID"] = wsID
	merged["TASCH_WORKSPACE_NAME"] = wsName
	merged["TASCH_WORKDIR"] = workDir

	return merged, nil
}
