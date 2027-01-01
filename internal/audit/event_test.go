package audit

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanRemovesLogInjection(t *testing.T) {
	nasty := "a\nb\r\x00\x1b[31m\u2028\u202e\ufeff\xffz"
	e := Event{Actor: nasty, Role: nasty, AuthMethod: nasty, Source: nasty, Action: nasty, Result: nasty,
		RequestID: nasty, Targets: []Target{{nasty, nasty}}}.clean()
	for _, s := range []string{e.Actor, e.Role, e.AuthMethod, e.Source, e.Action, e.Result, e.RequestID,
		e.Targets[0].Kind, e.Targets[0].ID} {
		if !utf8.ValidString(s) || strings.ContainsAny(s, "\n\r\x00\x1b\u2028\u202e\ufeff\xff") ||
			!strings.HasPrefix(s, "a?b??") || !strings.HasSuffix(s, "z") {
			t.Errorf("not cleaned: %q", s)
		}
	}
}

func TestCleanCapsSizes(t *testing.T) {
	long := strings.Repeat("é\"<", 1<<16)
	targets := make([]Target, 5000)
	for i := range targets {
		targets[i] = Target{long, long}
	}
	in := Event{Actor: long, Role: long, AuthMethod: long, Source: long, Action: long, Result: long,
		RequestID: long, Targets: targets}
	e := in.clean()
	if len(e.Actor) > 128 || !utf8.ValidString(e.Actor) || len(e.Targets) != 1000 || e.TargetsOmitted != 4000 {
		t.Fatalf("actor %d targets %d omitted %d", len(e.Actor), len(e.Targets), e.TargetsOmitted)
	}
	if targets[0].ID != long {
		t.Error("clean changed the caller's slice")
	}
	line, _, err := encode(&Entry{Version: formatVersion, Seq: 1, Event: e, Prev: zeroHash})
	if err != nil || len(line) >= maxLine {
		t.Fatalf("largest event makes a %d byte line, %v", len(line), err)
	}
}

func TestCommandIsOnlyHashed(t *testing.T) {
	d := HashCommand("mysql -phunter2")
	if d == nil || d.Length != 15 || len(d.SHA256) != 64 {
		t.Fatalf("%+v", d)
	}
	// A digest built by hand cannot be used to smuggle the command in.
	e := Event{Command: &CommandDigest{SHA256: "mysql -phunter2", Length: 15}}.clean()
	line, _, err := encode(&Entry{Version: formatVersion, Seq: 1, Event: e, Prev: zeroHash})
	if err != nil || bytes.Contains(line, []byte("hunter2")) || !bytes.Contains(line, []byte(`"length":15`)) {
		t.Fatalf("%s %v", line, err)
	}
}
