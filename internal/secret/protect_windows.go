//go:build windows

package secret

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// dpapiMagic tags a Windows DPAPI blob so a truncated or foreign file is recognised instead of being
// handed to CryptUnprotectData as if it were ours.
const dpapiMagic = "dpapi1:"

// appEntropy is mixed into every DPAPI blob.
//
// DPAPI scoped to the current user already stops *other users* from reading these blobs, but any
// process running as the same user can call CryptUnprotectData on them. Entropy is not a secret - it
// lives in this binary - so it is not defence against a determined same-user attacker. What it does
// buy is domain separation: a generic "unprotect every blob you find" tool, or another program that
// happens to read this file, cannot decode it without also knowing Tasch's entropy.
var appEntropy = []byte("tasch/secret/v1")

// protect encrypts plaintext with DPAPI, scoped to the current user.
func protect(plaintext []byte) ([]byte, error) {
	if len(plaintext) == 0 {
		return nil, errors.New("refusing to protect an empty secret")
	}

	in := windows.DataBlob{Data: &plaintext[0], Size: uint32(len(plaintext))}
	entropy := windows.DataBlob{Data: &appEntropy[0], Size: uint32(len(appEntropy))}
	var out windows.DataBlob

	// CRYPTPROTECT_UI_FORBIDDEN: nothing here may pop a dialog. A prompt would hang a node started
	// as a service, where there is no interactive session to answer it.
	err := windows.CryptProtectData(&in, nil, &entropy, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	if err != nil {
		return nil, fmt.Errorf("could not encrypt the secret with Windows DPAPI: %w", err)
	}
	// The blob is allocated with task memory by the OS, so it must be freed, and its contents copied
	// into Go memory before that free runs.
	defer windows.CoTaskMemFree(unsafe.Pointer(out.Data))

	return append([]byte(dpapiMagic), unsafe.Slice(out.Data, out.Size)...), nil
}

// unprotect decrypts a blob written by protect.
func unprotect(blob []byte) ([]byte, error) {
	if len(blob) <= len(dpapiMagic) || string(blob[:len(dpapiMagic)]) != dpapiMagic {
		return nil, errors.New("the stored secret is not in DPAPI format; it may predate this version of Tasch")
	}
	body := blob[len(dpapiMagic):]

	in := windows.DataBlob{Data: &body[0], Size: uint32(len(body))}
	entropy := windows.DataBlob{Data: &appEntropy[0], Size: uint32(len(appEntropy))}
	var out windows.DataBlob

	err := windows.CryptUnprotectData(&in, nil, &entropy, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	if err != nil {
		return nil, dpapiError(err)
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(out.Data))

	// Copy out of task memory for the same reason protect does: the defer frees it as this returns.
	plaintext := make([]byte, out.Size)
	copy(plaintext, unsafe.Slice(out.Data, out.Size))

	return plaintext, nil
}

// dpapiError explains the one failure mode an operator can actually act on.
//
// CryptUnprotectData fails when the blob was protected by a different user or on a different machine,
// which is exactly what happens when a state directory is copied between hosts, or when a token
// stored by an interactive user is later read by a service running as LocalSystem.
func dpapiError(err error) error {
	return fmt.Errorf("could not decrypt the stored secret with Windows DPAPI (%w).\n"+
		"DPAPI secrets only open for the Windows account that protected them, so this happens when\n"+
		"the state directory was copied from another machine, or when the tasch service runs as a\n"+
		"different account than the user who ran `tasch setup`. Set TASCH_AUTH_TOKEN in the\n"+
		"service's environment, or store the token again from the account that runs the service", err)
}
