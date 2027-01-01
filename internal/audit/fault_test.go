package audit

import (
	"io/fs"
	"sync"
	"syscall"
)

// faultFS is the real file system with a disk that can fill up and calls that can fail.
type faultFS struct {
	osFS
	mu           sync.Mutex
	limit        int64 // largest offset a write may reach; 0 = no limit
	failSync     bool
	failTruncate bool
	failRename   bool
	failRemove   bool
	dirty        bool // written and not yet synced
	syncs        int
}

func (f *faultFS) set(fn func(*faultFS)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *faultFS) OpenFile(name string, flag int, perm fs.FileMode) (File, error) {
	file, err := f.osFS.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &faultFile{File: file, fs: f}, nil
}

func (f *faultFS) Rename(from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRename {
		return syscall.EACCES
	}
	return f.osFS.Rename(from, to)
}

func (f *faultFS) Remove(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failRemove {
		return syscall.EACCES
	}
	return f.osFS.Remove(name)
}

type faultFile struct {
	File
	fs *faultFS
}

func (f *faultFile) WriteAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	f.fs.dirty = true
	if lim := f.fs.limit; lim > 0 && off+int64(len(p)) > lim {
		n, _ := f.File.WriteAt(p[:max(lim-off, 0)], off)
		return n, syscall.ENOSPC
	}
	return f.File.WriteAt(p, off)
}

func (f *faultFile) Sync() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.fs.failSync {
		return syscall.EIO
	}
	f.fs.dirty = false
	f.fs.syncs++
	return f.File.Sync()
}

func (f *faultFile) Truncate(n int64) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.fs.failTruncate {
		return syscall.EIO
	}
	return f.File.Truncate(n)
}
