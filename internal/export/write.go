package export

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
)

// writer produces the format. Memory use does not depend on the number of records.
type writer struct {
	out    *bufio.Writer
	sum    hash.Hash
	counts map[Kind]int
}

func newWriter(w io.Writer, h Header) (*writer, error) {
	h.Format, h.Version = FormatName, FormatVersion
	out := &writer{out: bufio.NewWriterSize(w, 1<<20), sum: sha256.New(), counts: map[Kind]int{}}
	return out, out.line(h)
}

func (w *writer) line(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	w.sum.Write(data)
	_, err = w.out.Write(data)
	return err
}

func (w *writer) record(kind Kind, key string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("%s %q: %w", kind, key, err)
	}
	w.counts[kind]++
	return w.line(Record{Kind: kind, Key: key, Data: data})
}

func (w *writer) finish() error {
	end := footer{Kind: kindEnd, Counts: w.counts, SHA256: hex.EncodeToString(w.sum.Sum(nil))}
	if err := w.line(end); err != nil {
		return err
	}
	return w.out.Flush()
}
