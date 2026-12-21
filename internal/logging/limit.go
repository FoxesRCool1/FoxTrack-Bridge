package logging

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Limiter lets the first Burst identical lines through in each Window and
// counts the rest. When the next window opens, the first line of it carries
// the tally as "(repeated N times)". A printer that is off for an hour then
// writes a few lines a minute instead of 720.
type Limiter struct {
	Burst  int
	Window time.Duration
	Now    func() time.Time // a test swaps it

	mu   sync.Mutex
	keys map[string]*limitState
}

type limitState struct {
	start      time.Time
	passed     int
	suppressed int
}

// NewLimiter is 3 identical lines per minute.
func NewLimiter() *Limiter {
	return &Limiter{Burst: 3, Window: time.Minute, Now: time.Now, keys: map[string]*limitState{}}
}

// Allow reports whether line should be written. When it should and lines were
// held back in the window before, the second result is the summary to write
// first (the same line with "(repeated N times)" added).
func (l *Limiter) Allow(line string) (ok bool, summary string) {
	now := l.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.keys == nil {
		l.keys = map[string]*limitState{}
	}
	st := l.keys[line]
	if st == nil || now.Sub(st.start) >= l.Window {
		if st != nil && st.suppressed > 0 {
			summary = fmt.Sprintf("%s (repeated %d times)", line, st.suppressed)
		}
		if len(l.keys) > 256 {
			for k, s := range l.keys {
				if now.Sub(s.start) >= 10*l.Window {
					delete(l.keys, k)
				}
			}
		}
		l.keys[line] = &limitState{start: now, passed: 1}
		return true, summary
	}
	if st.passed < l.Burst {
		st.passed++
		return true, ""
	}
	st.suppressed++
	return false, ""
}

// Debug switch: FOXTRACK_BRIDGE_DEBUG=1 (or true/yes/on), or "debug_log": true
// in config.json. Off by default.
var configDebug atomic.Bool

// SetConfigDebug applies the config's debug_log field.
func SetConfigDebug(on bool) { configDebug.Store(on) }

// Debug reports whether the chatty per-report lines should be written.
func Debug() bool {
	if configDebug.Load() {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("FOXTRACK_BRIDGE_DEBUG"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
