package audit

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

// build returns n chained lines, each ending in a newline, and the head after each.
func build(t testing.TB, n int) ([][]byte, []Head) {
	t.Helper()
	var lines [][]byte
	var heads []Head
	prev := zeroHash
	for i := 1; i <= n; i++ {
		e := Entry{Version: formatVersion, Seq: uint64(i), Time: time.Unix(int64(i), 0).UTC(), Prev: prev,
			Event: Event{Actor: "ada", Action: "job.cancel", Result: ResultOK, Targets: []Target{{"job", "j" + strings.Repeat("x", i)}}}}
		line, hash, err := encode(&e)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, append(line, '\n'))
		heads = append(heads, Head{Seq: e.Seq, Hash: hash, Time: e.Time})
		prev = hash
	}
	return lines, heads
}

func join(lines ...[]byte) []byte { return bytes.Join(lines, nil) }

func check(data []byte, opts VerifyOptions) (Report, error) {
	return Verify(bytes.NewReader(data), opts)
}

func wantBad(t *testing.T, data []byte, opts VerifyOptions, line int) *BadLine {
	t.Helper()
	_, err := check(data, opts)
	var bad *BadLine
	if !errors.As(err, &bad) {
		t.Fatalf("err = %v, want a bad line %d", err, line)
	}
	if bad.Line != line {
		t.Fatalf("bad line = %d (%v), want %d", bad.Line, bad, line)
	}
	return bad
}

func TestVerifyIntact(t *testing.T) {
	l, h := build(t, 5)
	rep, err := check(join(l...), VerifyOptions{Anchors: h})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Records != 5 || rep.FirstSeq != 1 || rep.Head.Seq != 5 || rep.Head.Hash != h[4].Hash {
		t.Fatalf("report %+v", rep)
	}
	if _, err := check(nil, VerifyOptions{}); err != nil {
		t.Fatalf("empty log: %v", err)
	}
	// A whole last line without its newline is still a whole record.
	if _, err := check(bytes.TrimSuffix(join(l...), []byte("\n")), VerifyOptions{Anchors: h}); err != nil {
		t.Fatalf("no final newline: %v", err)
	}
}

func TestVerifyTampering(t *testing.T) {
	l, h := build(t, 5)
	changed := bytes.Replace(l[2], []byte(`"actor":"ada"`), []byte(`"actor":"eve"`), 1)

	// A forged record that is itself consistent, placed after record 2.
	forged := Entry{Version: formatVersion, Seq: 3, Prev: h[1].Hash, Event: Event{Actor: "eve"}}
	fl, _, err := encode(&forged)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		data []byte
		line int
	}{
		{"changed", join(l[0], l[1], changed, l[3], l[4]), 3},
		{"changed last", join(l[0], l[1], l[2], l[3], bytes.Replace(l[4], []byte("ada"), []byte("eve"), 1)), 5},
		{"changed hash", join(l[0], bytes.Replace(l[1], []byte(h[1].Hash), []byte(h[0].Hash), 1), l[2]), 2},
		{"removed", join(l[0], l[1], l[3], l[4]), 3},
		{"inserted copy", join(l[0], l[1], l[1], l[2]), 3},
		{"inserted junk", join(l[0], []byte("hello\n"), l[1]), 2},
		{"inserted empty line", join(l[0], []byte("\n"), l[1]), 2},
		// The forged record links correctly, so the line after it is the first that cannot.
		{"inserted forged", join(l[0], l[1], append(fl, '\n'), l[2]), 4},
		{"reordered", join(l[0], l[2], l[1], l[3], l[4]), 2},
		{"start removed", join(l[2], l[3], l[4]), 1},
		{"last line cut in half", join(l[0], l[1][:len(l[1])/2]), 2},
		{"junk at the end", join(l[0], []byte("{}\n")), 2},
		{"huge line", join(l[0], bytes.Repeat([]byte("a"), maxLine+10)), 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { wantBad(t, c.data, VerifyOptions{}, c.line) })
	}
}

// What the chain alone cannot see, and an anchor can.
func TestVerifyAnchorsCatchTruncationAndRewrite(t *testing.T) {
	l, h := build(t, 5)
	cut := join(l[0], l[1], l[2])
	if _, err := check(cut, VerifyOptions{}); err != nil {
		t.Fatalf("a cut end looks intact without an anchor, got %v", err)
	}
	wantBad(t, cut, VerifyOptions{Anchors: h[4:]}, 0)
	wantBad(t, nil, VerifyOptions{Anchors: h[4:]}, 0)

	other := h[1]
	other.Hash = h[0].Hash
	wantBad(t, join(l...), VerifyOptions{Anchors: []Head{other}}, 2)
}

func TestVerifyMissingStart(t *testing.T) {
	l, h := build(t, 4)
	rep, err := check(join(l[2], l[3]), VerifyOptions{AllowMissingStart: true, Anchors: h[1:3]})
	if err != nil || rep.FirstSeq != 3 || rep.Records != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
}

func TestVerifyPruned(t *testing.T) {
	l, h := build(t, 4)
	e := Entry{Version: formatVersion, Seq: 5, Prev: h[3].Hash, Pruned: &Pruned{ThroughSeq: 2, ThroughHash: h[1].Hash}}
	p, _, _ := encode(&e)
	if _, err := check(join(l[2], l[3], append(p, '\n')), VerifyOptions{}); err != nil {
		t.Fatalf("retention accounts for the start: %v", err)
	}
	// Removing more than retention did is still seen.
	wantBad(t, join(l[3], append(p, '\n')), VerifyOptions{}, 1)
}

func TestVerifyRecovery(t *testing.T) {
	l, h := build(t, 3)
	torn := l[2][:20]
	rec := func(tl []TornLine) []byte {
		e := Entry{Version: formatVersion, Seq: 3, Prev: h[1].Hash, Recovery: &Recovery{Torn: tl}}
		line, _, err := encode(&e)
		if err != nil {
			t.Fatal(err)
		}
		return append(line, '\n')
	}
	good := rec([]TornLine{tornOf(torn)})
	data := join(l[0], l[1], torn, []byte("\n"), good)
	rep, err := check(data, VerifyOptions{})
	if err != nil || len(rep.Recovered) != 1 || rep.Recovered[0] != 3 || rep.Records != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	// The torn bytes cannot be edited or removed afterwards.
	wantBad(t, bytes.Replace(data, torn, l[2][:21], 1), VerifyOptions{}, 3)
	wantBad(t, join(l[0], l[1], good), VerifyOptions{}, 3)
	// A complete line that does not match its hash is tampering, not a crash.
	bad := bytes.Replace(l[2], []byte("ada"), []byte("eve"), 1)
	covered := rec([]TornLine{tornOf(bytes.TrimSuffix(bad, []byte("\n")))})
	wantBad(t, join(l[0], l[1], bad, covered), VerifyOptions{}, 3)
}

// FuzzVerify splices arbitrary bytes into a good log. Whatever the result, Verify must not panic,
// and with the head kept elsewhere it must accept nothing but the original.
func FuzzVerify(f *testing.F) {
	l, h := build(f, 4)
	good := join(l...)
	last := h[3]
	f.Add(0, 1, []byte{})
	f.Add(10, 0, []byte("x"))
	f.Add(len(l[0]), len(l[1]), l[2])
	f.Add(len(good)-1, 1, []byte{})
	f.Add(len(good), 0, []byte("\n"))
	f.Fuzz(func(t *testing.T, at, drop int, add []byte) {
		at = min(max(at, 0), len(good))
		drop = min(max(drop, 0), len(good)-at)
		data := join(good[:at], add, good[at+drop:])
		_, _ = check(add, VerifyOptions{})
		_, err := check(data, VerifyOptions{Anchors: []Head{last}})
		same := bytes.Equal(bytes.TrimSuffix(data, []byte("\n")), bytes.TrimSuffix(good, []byte("\n")))
		// Records written after the anchor would be legitimate, but the fuzzer cannot compute
		// their hashes, so any accepted difference is a fault.
		if same != (err == nil) {
			t.Fatalf("same=%v err=%v data=%q", same, err, data)
		}
	})
}
