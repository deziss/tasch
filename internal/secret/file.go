package secret

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// WriteFile replaces path with a protected copy of data: DPAPI for the current account on Windows,
// mode 0600 elsewhere. A crash leaves the old file or the new one, never half of either.
//
// Unlike Store it takes a path, for values that do not belong in the node's state directory: a
// person's sign-in must work on a machine where that directory belongs to the service.
func WriteFile(path string, data []byte) error {
	blob, err := protect(data)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*") // created with mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // gone already once renamed
	_, err = f.Write(blob)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
		// Windows refuses while another process is reading the old file, which takes a moment at most.
		for i := 0; err != nil && runtime.GOOS == "windows" && i < 20; i++ {
			time.Sleep(10 * time.Millisecond)
			err = os.Rename(f.Name(), path)
		}
	}
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", path, err)
	}
	return nil
}

// ReadFile returns what WriteFile stored. It refuses a file other accounts can read or change,
// because the value must then be assumed to be known.
func ReadFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read only
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %04o, so other accounts may have read or changed it; replace its contents, or set mode 0600 if you are sure nobody did",
			path, info.Mode().Perm())
	}
	blob := make([]byte, info.Size())
	if _, err := f.ReadAt(blob, 0); err != nil {
		return nil, err
	}
	value, err := unprotect(blob)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", path, err)
	}
	return value, nil
}
