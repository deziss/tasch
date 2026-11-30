//go:build !windows

package secret

import "errors"

// plainMagic tags a value on platforms with no OS-level protection available.
const plainMagic = "plain1:"

// errWrongPlatform is returned when a secret was protected on a different OS than this one.
var errWrongPlatform = errors.New(
	"the stored secret was protected on a different operating system and cannot be read here; " +
		"store the token again with `tasch setup` on this machine, or export TASCH_AUTH_TOKEN")

// On Linux and macOS there is no OS facility equivalent to DPAPI that works without a passphrase:
// the value cannot be tied to a user identity that the process can obtain non-interactively. So there
// is no encryption here, and pretending otherwise would be worse than the status quo - it would imply
// a protection that does not exist.
//
// What this package still provides on these platforms is the separation itself: the token leaves
// config.yaml, so it stops appearing in config backups, `tasch config` dumps, and support bundles,
// and it lives in its own file with 0600 permissions in a 0750 directory, which is a tighter and more
// obviously auditable boundary than a YAML file an operator is tempted to commit.
//
// Anyone needing the value encrypted at rest on Linux should keep it in their own secret manager and
// supply it through TASCH_AUTH_TOKEN.
func protect(plaintext []byte) ([]byte, error) {
	blob := make([]byte, 0, len(plainMagic)+len(plaintext))
	blob = append(blob, plainMagic...)
	return append(blob, plaintext...), nil
}

func unprotect(blob []byte) ([]byte, error) {
	if len(blob) < len(plainMagic) || string(blob[:len(plainMagic)]) != plainMagic {
		// A DPAPI blob here means the state directory was copied off a Windows node; the value is
		// not recoverable on this one, and saying so beats returning garbage as a token.
		return nil, errWrongPlatform
	}
	return blob[len(plainMagic):], nil
}
