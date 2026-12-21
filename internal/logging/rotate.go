// Package logging holds the Bridge's log plumbing: a size-capped rotating
// file, a limiter for identical repeated lines, and the debug switch.
package logging

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
)

// Rotator is an io.Writer that appends to Path and, once the file would pass
// MaxBytes, moves it to Path.1 (and Path.1 to Path.2, up to Keep-1 old files).
// With MaxBytes 5 MB and Keep 3 that is bridge.log, bridge.log.1, bridge.log.2.
//
// Logging must never stop the Bridge: Write always reports success. A failure
// is remembered (Err) and the file is retried on the next write.
type Rotator struct {
	Path     string
	MaxBytes int64
	Keep     int // files kept in total, including the live one

	mu   sync.Mutex
	f    *os.File
	size int64
	err  error
}

// NewRotator makes the folder and opens the file. When it cannot, it returns
// the error and a Rotator that drops writes, so a caller may carry on.
func NewRotator(path string, maxBytes int64, keep int) (*Rotator, error) {
	if keep < 1 {
		keep = 1
	}
	r := &Rotator{Path: path, MaxBytes: maxBytes, Keep: keep}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		r.err = err
		return r, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.open(); err != nil {
		return r, err
	}
	return r, nil
}

func (r *Rotator) open() error {
	f, err := os.OpenFile(r.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		r.err = err
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		r.err = err
		return err
	}
	r.f, r.size, r.err = f, st.Size(), nil
	return nil
}

// Err is the last open, rotate or write error, nil when logging works.
func (r *Rotator) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *Rotator) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		if r.open() != nil {
			return len(p), nil
		}
	}
	if r.size > 0 && r.size+int64(len(p)) > r.MaxBytes {
		r.rotate()
		if r.f == nil {
			return len(p), nil
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	if err != nil {
		r.err = err
	}
	return len(p), nil
}

// rotate shifts the old files up by one. Only files named Path.N are ever
// removed or replaced; nothing else in the folder is touched.
func (r *Rotator) rotate() {
	r.f.Close()
	r.f = nil
	oldest := r.Path + "." + strconv.Itoa(r.Keep-1)
	if r.Keep > 1 {
		_ = os.Remove(oldest)
		for i := r.Keep - 2; i >= 1; i-- {
			_ = os.Rename(r.Path+"."+strconv.Itoa(i), r.Path+"."+strconv.Itoa(i+1))
		}
		_ = os.Rename(r.Path, r.Path+".1")
	} else {
		_ = os.Remove(r.Path)
	}
	r.open()
}

// Close closes the file. Later writes reopen it.
func (r *Rotator) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}
