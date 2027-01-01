package export

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
)

// ReadFile verifies the whole file and then passes each record to fn, in the order of Kinds.
// fn is not called at all if the file is incomplete or damaged.
func ReadFile(path string, fn func(Record) error) (*Summary, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	sum, err := Read(f, nil)
	if err != nil || fn == nil {
		return sum, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return Read(f, fn)
}

// Read checks an export and passes its records to fn, which may be nil.
//
// Damage is only known for certain at the end of the file, after fn has seen the records. Unless fn
// can undo what it did, use ReadFile.
func Read(r io.Reader, fn func(Record) error) (*Summary, error) {
	in := bufio.NewReaderSize(r, 1<<20)
	line, err := in.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	sum := &Summary{Counts: map[Kind]int{}}
	if json.Unmarshal(line, &sum.Header) != nil || sum.Header.Format != FormatName {
		return nil, ErrNotExport
	}
	if sum.Header.Version != FormatVersion {
		return nil, fmt.Errorf("%w: the file has version %d, this build reads %d",
			ErrVersion, sum.Header.Version, FormatVersion)
	}

	digest := sha256.New()
	digest.Write(line)
	for n := 2; ; n++ {
		line, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: it stops in line %d", ErrIncomplete, n)
		}
		if err != nil {
			return nil, err
		}
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return nil, fmt.Errorf("%w: line %d: %v", ErrDamaged, n, err)
		}
		if rec.Kind == kindEnd {
			if err := checkEnd(line, sum.Counts, hex.EncodeToString(digest.Sum(nil))); err != nil {
				return nil, err
			}
			if _, err := in.ReadByte(); !errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("%w: there is more after the last line", ErrDamaged)
			}
			return sum, nil
		}
		if !slices.Contains(Kinds, rec.Kind) {
			return nil, fmt.Errorf("%w: line %d has the unknown kind %q", ErrDamaged, n, rec.Kind)
		}
		digest.Write(line)
		sum.Counts[rec.Kind]++
		if fn != nil {
			if err := fn(rec); err != nil {
				return nil, fmt.Errorf("%s %q: %w", rec.Kind, rec.Key, err)
			}
		}
	}
}

func checkEnd(line []byte, counts map[Kind]int, digest string) error {
	var end footer
	if err := json.Unmarshal(line, &end); err != nil {
		return fmt.Errorf("%w: last line: %v", ErrDamaged, err)
	}
	if end.SHA256 != digest {
		return fmt.Errorf("%w: the checksum does not match", ErrDamaged)
	}
	if !maps.Equal(end.Counts, counts) {
		return fmt.Errorf("%w: it holds %v records but should hold %v", ErrDamaged, counts, end.Counts)
	}
	return nil
}
