package history

import (
	"encoding/json"
	"log"
	"math/rand"
	"os"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/internal/safego"
)

// A print that could not be written stays in pending-history.json and in
// memory and is retried in the background (backoff with jitter) until it is in
// history.jsonl. After a restart the file is read again and the retry resumes.

func (s *state) hasPending(k recKey) bool {
	for _, p := range s.pending {
		if p.key() == k {
			return true
		}
	}
	return false
}

func (s *state) loadPending() {
	data, err := os.ReadFile(s.path(pendingName))
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[history] cannot read %s: %v", pendingName, err)
		}
		return
	}
	var recs []Record
	if err := json.Unmarshal(data, &recs); err != nil {
		backup, berr := backupCorrupt(s.path(pendingName))
		log.Printf("[history] %s is damaged (%v); copy kept in %s (%v)", pendingName, err, backup, berr)
		return
	}
	s.pending = recs
}

func (s *state) savePending() {
	p := s.path(pendingName)
	if len(s.pending) == 0 {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("[history] could not remove %s: %v", pendingName, err)
		}
		return
	}
	data, err := json.Marshal(s.pending)
	if err == nil {
		if err = os.MkdirAll(s.dir, 0755); err == nil {
			err = config.WriteFileAtomic(p, data, 0600)
		}
	}
	if err != nil {
		log.Printf("[history] could not write %s (%v); the print is kept in memory", pendingName, err)
	}
}

func (s *state) addPending(r Record) {
	s.pending = append(s.pending, r)
	s.savePending()
	s.startRetry()
}

// dropSavedPending forgets pending prints that are already in the store, for
// instance when a write failed after the line reached the disk.
func (s *state) dropSavedPending() {
	if len(s.pending) == 0 {
		return
	}
	kept := make([]Record, 0, len(s.pending))
	for _, p := range s.pending {
		if _, ok := s.keys[p.key()]; !ok {
			kept = append(kept, p)
		}
	}
	if len(kept) != len(s.pending) {
		s.pending = kept
		s.savePending()
	}
}

// flushPending tries to write every pending print. It does not notify
// listeners: they were told when the print ended.
func (s *state) flushPending() {
	if len(s.pending) == 0 {
		return
	}
	if s.ready && !s.legacy {
		// A failed write may still have reached the disk; look again so the
		// retry does not add a second line.
		if err := s.scanLive(); err != nil && !os.IsNotExist(err) {
			return
		}
		s.dropSavedPending()
		if len(s.pending) == 0 {
			return
		}
	}
	if err := s.write(s.pending); err != nil {
		return
	}
	log.Printf("[history] saved %d waiting print(s)", len(s.pending))
	s.pending = nil
	s.savePending()
	s.maybeCompact()
}

func (s *state) startRetry() {
	if s.retrying {
		return
	}
	s.retrying = true
	base, ceiling := retryBase, retryMax
	safego.Go("history retry", func() { retryLoop(s, base, ceiling) })
}

func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

func retryLoop(s *state, base, ceiling time.Duration) {
	delay := base
	for {
		time.Sleep(jitter(delay))
		mu.Lock()
		cur, err := ensure()
		if cur != s { // the data folder changed
			s.retrying = false
			mu.Unlock()
			return
		}
		if err == nil {
			s.flushPending()
		}
		done := len(s.pending) == 0
		if done {
			s.retrying = false
		}
		mu.Unlock()
		if done {
			return
		}
		delay = min(delay*2, ceiling)
	}
}
