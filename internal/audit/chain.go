package audit

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

const (
	formatVersion = 1
	// maxLine bounds what Verify holds in memory; the caps in Event keep real lines well below it.
	maxLine = 1 << 20
	// maxTorn is more incomplete lines in a row than repeated crashes would leave.
	maxTorn = 100
)

// zeroHash is the Prev of the first record.
const zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

// Head identifies the newest record of a log. Kept somewhere else, it lets Verify detect a log
// that was rewritten or cut short.
type Head struct {
	Seq  uint64    `json:"seq"`
	Hash string    `json:"hash"`
	Time time.Time `json:"time"`
}

// VerifyOptions adjusts Verify.
type VerifyOptions struct {
	// Anchors are heads that were kept elsewhere. Each must still be in the log, unless it is
	// older than where the log now starts.
	Anchors []Head
	// AllowMissingStart accepts a log that does not begin at record 1 and has no record of
	// retention removing the start, for checking a single rotated file.
	AllowMissingStart bool
}

// Report says what Verify read. On failure it covers the records before the bad line.
type Report struct {
	Records   uint64
	FirstSeq  uint64
	Head      Head
	Recovered []uint64 // sequence numbers of recovery records, worth a look
}

// BadLine is the first line that does not fit the chain.
type BadLine struct {
	File   string // empty for a plain reader
	Line   int    // from 1, within the file; 0 if the problem is not one line
	Seq    uint64 // the sequence number expected there
	Reason string
}

func (b *BadLine) Error() string {
	where := "end of log"
	if b.Line > 0 {
		where = fmt.Sprintf("line %d", b.Line)
	}
	if b.File != "" {
		where = b.File + ": " + where
	}
	return fmt.Sprintf("audit log: %s (record %d): %s", where, b.Seq, b.Reason)
}

// Each line is a JSON object whose last member is the SHA-256 of the same object without it. The
// hash covers the exact bytes, so nothing depends on how JSON happens to be formatted again.
const (
	hashKey    = `,"hash":"`
	hashSuffix = len(hashKey) + 2*sha256.Size + len(`"}`)
)

// encode returns the line for an entry, without a newline, and its hash.
func encode(e *Entry) ([]byte, string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return nil, "", fmt.Errorf("audit: encoding a record: %w", err)
	}
	body := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	line := append(body[:len(body)-1], hashKey...)
	line = append(append(line, hash...), `"}`...)
	return line, hash, nil
}

// complete reports whether a line was written to the end. Only an incomplete one can be the
// remains of a crash.
func complete(line []byte) bool {
	n := len(line) - hashSuffix
	return n > 0 && string(line[n:n+len(hashKey)]) == hashKey && string(line[len(line)-2:]) == `"}`
}

// decode parses a complete line and checks it against its own hash.
func decode(line []byte) (Entry, string, error) {
	var e Entry
	n := len(line) - hashSuffix
	hash := string(line[n+len(hashKey) : len(line)-2])
	body := append(bytes.Clone(line[:n]), '}')
	if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != hash {
		return e, "", errors.New("the line was changed: it does not match its hash")
	}
	if err := json.Unmarshal(body, &e); err != nil {
		return e, "", fmt.Errorf("not a record: %w", err)
	}
	if e.Version != formatVersion {
		return e, "", fmt.Errorf("unknown format version %d", e.Version)
	}
	return e, hash, nil
}

// rawLine is one line as read. Data is nil when the line is longer than maxLine.
type rawLine struct {
	data  []byte
	torn  TornLine // hash and length of the whole line, however long
	ended bool     // a newline followed
}

// tornOf identifies an incomplete line.
func tornOf(line []byte) TornLine {
	sum := sha256.Sum256(line)
	return TornLine{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(line))}
}

// readLine reads the next line in bounded memory. It returns io.EOF when nothing is left.
func readLine(r *bufio.Reader) (rawLine, error) {
	var l rawLine
	h := sha256.New()
	long := false
	for {
		chunk, err := r.ReadSlice('\n')
		if err == nil {
			chunk, l.ended = chunk[:len(chunk)-1], true
		}
		h.Write(chunk)
		l.torn.Bytes += int64(len(chunk))
		if long = long || len(l.data)+len(chunk) > maxLine; long {
			l.data = nil
		} else {
			l.data = append(l.data, chunk...)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && l.torn.Bytes == 0:
			return l, io.EOF
		case err != nil && !errors.Is(err, io.EOF):
			return l, err
		}
		l.torn.SHA256 = hex.EncodeToString(h.Sum(nil))
		return l, nil
	}
}

// verifier follows the chain over one or more files.
type verifier struct {
	opts    VerifyOptions
	anchors map[uint64][]string
	rep     Report

	file string
	line int

	torn     []TornLine // incomplete lines waiting for a recovery record
	tornFile string
	tornLine int

	firstPrev    string
	startCovered bool // a retention record accounts for where the log begins
}

func newVerifier(opts VerifyOptions) *verifier {
	v := &verifier{opts: opts, anchors: map[uint64][]string{}}
	for _, a := range opts.Anchors {
		v.anchors[a.Seq] = append(v.anchors[a.Seq], a.Hash)
	}
	return v
}

func (v *verifier) expected() uint64 {
	if v.rep.Records == 0 {
		return 1
	}
	return v.rep.Head.Seq + 1
}

func (v *verifier) bad(file string, line int, format string, args ...any) error {
	return &BadLine{File: file, Line: line, Seq: v.expected(), Reason: fmt.Sprintf(format, args...)}
}

// badTorn blames the first unexplained incomplete line.
func (v *verifier) badTorn() error {
	return v.bad(v.tornFile, v.tornLine, "an incomplete or foreign line that no recovery record accounts for")
}

func (v *verifier) read(file string, r io.Reader) error {
	v.file, v.line = file, 0
	br := bufio.NewReader(r)
	for {
		l, err := readLine(br)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("audit: reading %s: %w", file, err)
		}
		v.line++
		if err := v.add(l); err != nil {
			return err
		}
	}
}

func (v *verifier) add(l rawLine) error {
	if l.data == nil && l.torn.Bytes > 0 || !complete(l.data) {
		if len(v.torn) == 0 {
			v.tornFile, v.tornLine = v.file, v.line
		}
		if len(v.torn) == maxTorn {
			return v.badTorn()
		}
		v.torn = append(v.torn, l.torn)
		return nil
	}
	e, hash, err := decode(l.data)
	if err != nil {
		if len(v.torn) > 0 {
			return v.badTorn()
		}
		return v.bad(v.file, v.line, "%v", err)
	}

	var claimed []TornLine
	if e.Recovery != nil {
		claimed = e.Recovery.Torn
	}
	if !slices.Equal(claimed, v.torn) {
		if len(v.torn) > 0 {
			return v.badTorn()
		}
		return v.bad(v.file, v.line, "the incomplete lines this recovery record names are missing")
	}
	v.torn = nil

	if v.rep.Records == 0 {
		if e.Seq == 0 || e.Seq == 1 && e.Prev != zeroHash {
			return v.bad(v.file, v.line, "not the start of a chain")
		}
		v.rep.FirstSeq, v.firstPrev = e.Seq, e.Prev
		if hashes := v.anchors[e.Seq-1]; e.Seq > 1 && slices.ContainsFunc(hashes, func(h string) bool { return h != e.Prev }) {
			return v.bad(v.file, v.line, "does not follow the head that was kept for record %d", e.Seq-1)
		}
	} else if e.Seq != v.rep.Head.Seq+1 || e.Prev != v.rep.Head.Hash {
		return v.bad(v.file, v.line, "does not follow the line before: a record was removed, inserted or moved here")
	}
	if slices.ContainsFunc(v.anchors[e.Seq], func(h string) bool { return h != hash }) {
		return v.bad(v.file, v.line, "differs from the head that was kept for it: the log was rewritten")
	}
	if p := e.Pruned; p != nil && p.ThroughSeq == v.rep.FirstSeq-1 && p.ThroughHash == v.firstPrev {
		v.startCovered = true
	}
	if e.Recovery != nil {
		v.rep.Recovered = append(v.rep.Recovered, e.Seq)
	}
	v.rep.Records++
	v.rep.Head = Head{Seq: e.Seq, Hash: hash, Time: e.Time}
	return nil
}

// finish makes the checks that need the whole log. firstFile names the file it starts in.
func (v *verifier) finish(firstFile string) error {
	if len(v.torn) > 0 {
		return v.badTorn()
	}
	for _, a := range v.opts.Anchors {
		if a.Seq > v.rep.Head.Seq {
			return v.bad("", 0, "the log ends before record %d, whose head was kept: its end was cut off", a.Seq)
		}
	}
	if v.rep.FirstSeq > 1 && !v.startCovered && !v.opts.AllowMissingStart {
		return &BadLine{File: firstFile, Line: 1, Seq: 1, Reason: fmt.Sprintf(
			"the log starts at record %d and no retention record accounts for the ones before", v.rep.FirstSeq)}
	}
	return nil
}

// Verify checks a log read as one stream. A *BadLine error names the first line that does not fit.
//
// When a forged line links correctly to the one before it, the line named is the one after it,
// which is the first that cannot: the forgery is that line or the one before.
func Verify(r io.Reader, opts VerifyOptions) (Report, error) {
	v := newVerifier(opts)
	if err := v.read("", r); err != nil {
		return v.rep, err
	}
	return v.rep, v.finish("")
}
