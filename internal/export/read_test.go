package export

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sample(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := newWriter(&buf, Header{TaschVersion: "v0.11.2", Source: Source{Kind: SourceSingle}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"j1", "j2"} {
		if err := w.record(KindJob, id, map[string]string{"id": id, "command": "echo <a&b>"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.record(KindUsage, "alice", 12.5); err != nil {
		t.Fatal(err)
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestReadReturnsWhatWasWritten(t *testing.T) {
	var keys []string
	sum, err := Read(bytes.NewReader(sample(t)), func(r Record) error {
		keys = append(keys, string(r.Kind)+":"+r.Key)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(keys, " "); got != "job:j1 job:j2 usage:alice" {
		t.Errorf("records = %s", got)
	}
	if sum.Counts[KindJob] != 2 || sum.Counts[KindUsage] != 1 || sum.Header.TaschVersion != "v0.11.2" {
		t.Errorf("summary = %+v", sum)
	}
}

func TestReadRefusesAnythingButACompleteFile(t *testing.T) {
	good := string(sample(t))
	lines := strings.SplitAfter(good, "\n") // header, j1, j2, usage, end, ""
	tests := []struct {
		name, file string
		want       error
	}{
		{"empty", "", ErrNotExport},
		{"another file", "{\"hello\":1}\n", ErrNotExport},
		{"newer version", strings.Replace(good, `"version":1`, `"version":2`, 1), ErrVersion},
		{"cut after a record", strings.Join(lines[:3], ""), ErrIncomplete},
		{"cut inside a record", good[:len(lines[0])+10], ErrIncomplete},
		{"cut inside the last line", good[:len(good)-5], ErrIncomplete},
		{"last newline missing", good[:len(good)-1], ErrIncomplete},
		{"changed value", strings.Replace(good, "12.5", "13.5", 1), ErrDamaged},
		{"changed header", strings.Replace(good, "v0.11.2", "v0.11.3", 1), ErrDamaged},
		{"record removed", lines[0] + lines[1] + lines[3] + lines[4], ErrDamaged},
		{"records swapped", lines[0] + lines[2] + lines[1] + lines[3] + lines[4], ErrDamaged},
		{"changed count", strings.Replace(good, `"job":2`, `"job":3`, 1), ErrDamaged},
		{"changed checksum", strings.Replace(good, `"sha256":"`, `"sha256":"0`, 1), ErrDamaged},
		{"something after the end", good + "{}\n", ErrDamaged},
		{"not JSON", lines[0] + "nonsense\n" + lines[4], ErrDamaged},
		{"unknown kind", lines[0] + "{\"kind\":\"new\",\"key\":\"x\",\"data\":1}\n" + lines[4], ErrDamaged},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Read(strings.NewReader(tc.file), nil); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// An importer acts on records as they arrive, so it must not see any from a file that turns out to
// be damaged further on.
func TestReadFileVerifiesBeforeDelivering(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	good := sample(t)
	if err := os.WriteFile(path, good, 0600); err != nil {
		t.Fatal(err)
	}
	n := 0
	count := func(Record) error { n++; return nil }
	if _, err := ReadFile(path, count); err != nil || n != 3 {
		t.Fatalf("intact file: %d records, err %v", n, err)
	}

	if err := os.WriteFile(path, bytes.Replace(good, []byte("12.5"), []byte("13.5"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	n = 0
	if _, err := ReadFile(path, count); !errors.Is(err, ErrDamaged) || n != 0 {
		t.Errorf("damaged file: %d records, err %v, want none and ErrDamaged", n, err)
	}
}
