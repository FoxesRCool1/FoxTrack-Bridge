// Package instancelock keeps two Bridges from sharing one data folder. The
// holder takes an exclusive lock on <data folder>/bridge.lock and writes its
// process id and port into the file, so a second Bridge can find the first.
// The operating system drops the lock when the process ends, however it ends.
package instancelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// FileName is the lock file inside the data folder.
const FileName = "bridge.lock"

// ErrHeld means another process holds the lock.
var ErrHeld = errors.New("data folder is in use by another FoxTrack Bridge")

// Lock is a held (or released) instance lock.
type Lock struct {
	path string
	port int

	mu sync.Mutex
	f  *os.File
}

// Path returns the lock file path inside dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Acquire takes the lock on dir without waiting. It returns ErrHeld when
// another process has it. port is recorded for diagnostics and for a second
// Bridge to read.
func Acquire(dir string, port int) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	l := &Lock{path: Path(dir), port: port}
	if err := l.lock(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Lock) lock() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		return nil
	}
	// No truncate on open: the holder's file stays readable until we own it.
	f, err := os.OpenFile(l.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	if err := tryLock(f); err != nil {
		f.Close()
		return err
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprintf("pid=%d\nport=%d\n", os.Getpid(), l.port)), 0)
	l.f = f
	return nil
}

// Release gives the lock up (an update restart: the new process takes it).
// It is safe to call twice.
func (l *Lock) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return
	}
	unlock(l.f)
	l.f.Close()
	l.f = nil
}

// Reacquire takes the lock back after Release (the restart did not happen).
// It returns ErrHeld if another process took it meanwhile.
func (l *Lock) Reacquire() error { return l.lock() }

// Held reports whether this Lock currently holds the lock.
func (l *Lock) Held() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f != nil
}

// Info is what the holder wrote into the lock file.
type Info struct {
	PID  int
	Port int
}

// ReadInfo reads the holder's pid and port from dir's lock file. Missing or
// unreadable values are zero.
func ReadInfo(dir string) Info {
	var in Info
	b, err := os.ReadFile(Path(dir))
	if err != nil {
		return in
	}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			continue
		}
		switch k {
		case "pid":
			in.PID = n
		case "port":
			in.Port = n
		}
	}
	return in
}
