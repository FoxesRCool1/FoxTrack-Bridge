package webhook

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	mrand "math/rand"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/internal/lifecycle"
)

// The history outbox.
//
// Every print-history post is written to disk before it is sent and deleted
// only once FoxTrack answers 2xx, so a finished print survives an outage, a
// restart, a self-update and a revoked token. The outbox only SENDS: it never
// calls the history package, so a replay cannot charge Spoolman or raise an
// alert a second time. The wire payload is the same HistoryPayload as ever and
// FoxTrack dedupes replays on its side.
//
// Entries never expire by age. The one bound is outboxMaxEntries: past it the
// oldest entries are dropped (and logged loudly), so a bridge left running for
// months against a dead server cannot fill the disk or memory without limit.
// 10000 is far beyond any real backlog (a farm finishing 100 prints a day
// would need 100 days of total silence to reach it).

// Timing knobs; vars so tests can shrink them.
var (
	outboxBackoffBase    = 2 * time.Second
	outboxBackoffFactor  = 4
	outboxBackoffMax     = 30 * time.Minute
	outboxProbeEvery     = time.Hour // one probe entry while the token is refused
	outboxPermanentEvery = time.Hour // retry of an entry FoxTrack rejects for good
	outboxMaxEntries     = 10000
	outboxMaxParallel    = 4 // concurrent timer-driven sends
)

// outboxEntry is one pending history post. Only the exported fields are
// written to disk. The FoxTrack token is never stored.
type outboxEntry struct {
	ID        string         `json:"id"`
	Payload   HistoryPayload `json:"payload"`
	URL       string         `json:"url"`
	Attempts  int            `json:"attempts"`
	Created   time.Time      `json:"created"`
	Next      time.Time      `json:"next_attempt"`
	LastError string         `json:"last_error,omitempty"`

	apiKey    string     // token the caller passed; used for the first attempt only
	busy      bool       // a send is in flight; guarded by outbox.mu
	timer     *bgTimer   // pending retry; guarded by outbox.mu
	persisted bool       // the file on disk matches memory; guarded by fmu
	removed   bool       // delivered or dropped; guarded by fmu
	fmu       sync.Mutex // serialises file writes and removal for this entry
}

type outcome int

const (
	outOK        outcome = iota // 2xx
	outSkipped                  // 202 {"skipped":...}: a final answer
	outRefused                  // 401 / 403: the token or plan is refused
	outPermanent                // another 4xx FoxTrack will keep refusing
	outTransient                // network error, 5xx, 404, 429...
	outWaiting                  // no token yet
	outHeld                     // refused and not the probe; left alone
	outBusy                     // already being sent
)

type outbox struct {
	mu      sync.Mutex
	entries map[string]*outboxEntry
	refused string // token FoxTrack refused; "" when none
	waiting bool   // an attempt found no token
	probe   *bgTimer
	tokenFn func() string

	replayMu sync.Mutex     // one replay pass at a time
	diskWG   sync.WaitGroup // in-flight disk writes and removals
	// bgWG counts timer callbacks and replay goroutines that are scheduled or
	// running. Timer.Stop does not wait for a callback that already fired, so
	// stop waits on this instead. stopped refuses new ones; guarded by mu.
	bgWG    sync.WaitGroup
	stopped bool
	slots   chan struct{}

	startOnce sync.Once
}

var ob = newOutbox()

func newOutbox() *outbox {
	return &outbox{entries: map[string]*outboxEntry{}, slots: make(chan struct{}, outboxMaxParallel)}
}

// SetTokenSource tells the outbox where to read the current FoxTrack token, so
// a replay uses the token saved now rather than the one at enqueue time. An
// empty token makes entries wait.
func SetTokenSource(fn func() string) {
	ob.mu.Lock()
	ob.tokenFn = fn
	ob.mu.Unlock()
}

// OutboxPending is the number of history posts not yet accepted by FoxTrack.
func OutboxPending() int {
	ob.mu.Lock()
	defer ob.mu.Unlock()
	return len(ob.entries)
}

// StartOutbox loads the entries left on disk and replays them. Call it once
// at startup; later calls do nothing. It also registers the pre-restart hook
// that lets disk writes finish before a planned exit.
func StartOutbox() {
	ob.startOnce.Do(func() {
		lifecycle.OnPreRestart("outbox", ob.flush)
		ob.load()
		go ob.replayAll()
	})
}

func outboxDir() string { return filepath.Join(config.ConfigDir(), "outbox") }

// flush waits for in-flight disk writes, or for ctx.
func (o *outbox) flush(ctx context.Context) {
	done := make(chan struct{})
	go func() { o.diskWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		log.Printf("[outbox] pre-restart: disk writes still running at the deadline")
	}
}

// --- disk ------------------------------------------------------------------

func newEntryID() string {
	var b [4]byte
	_, _ = crand.Read(b[:])
	return fmt.Sprintf("%020d-%s", time.Now().UnixNano(), hex.EncodeToString(b[:]))
}

// load reads every entry file. Files that do not parse are renamed aside, never
// deleted.
func (o *outbox) load() {
	dir := outboxDir()
	files, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[outbox] cannot read %s: %v", dir, err)
		}
		return
	}
	loaded := 0
	for _, f := range files {
		name := f.Name()
		if f.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		var e outboxEntry
		if err == nil {
			err = json.Unmarshal(data, &e)
		}
		if err != nil || e.ID == "" || e.URL == "" {
			log.Printf("[outbox] %s is unreadable (%v); keeping it as %s.corrupt", name, err, name)
			_ = os.Rename(path, path+".corrupt")
			continue
		}
		e.persisted = true
		o.mu.Lock()
		if _, dup := o.entries[e.ID]; !dup {
			o.entries[e.ID] = &e
			loaded++
		}
		o.mu.Unlock()
	}
	if loaded > 0 {
		log.Printf("[outbox] %d history post(s) waiting to be sent", loaded)
	}
}

// persist writes e to disk. A failure (full disk) is logged and the entry stays
// in memory, where it is still sent and retried.
func (o *outbox) persist(e *outboxEntry) {
	o.mu.Lock()
	snap := outboxEntry{ID: e.ID, Payload: e.Payload, URL: e.URL, Attempts: e.Attempts,
		Created: e.Created, Next: e.Next, LastError: e.LastError}
	o.mu.Unlock()
	data, err := json.Marshal(&snap)
	if err != nil {
		log.Printf("[outbox] cannot encode entry for %s: %v", e.Payload.PrinterName, err)
		return
	}
	o.diskWG.Add(1)
	defer o.diskWG.Done()
	e.fmu.Lock()
	defer e.fmu.Unlock()
	if e.removed {
		return
	}
	dir := outboxDir()
	err = os.MkdirAll(dir, 0o700)
	if err == nil {
		err = config.WriteFileAtomic(filepath.Join(dir, e.ID+".json"), data, 0o600)
	}
	if err != nil {
		if e.persisted || e.Attempts == 0 {
			log.Printf("[outbox] cannot write entry to disk (%v); keeping the history post for %s in memory only", err, e.Payload.PrinterName)
		}
		e.persisted = false
		return
	}
	e.persisted = true
}

func (o *outbox) removeFile(e *outboxEntry) {
	o.diskWG.Add(1)
	defer o.diskWG.Done()
	e.fmu.Lock()
	defer e.fmu.Unlock()
	e.removed = true
	if err := os.Remove(filepath.Join(outboxDir(), e.ID+".json")); err != nil && !os.IsNotExist(err) {
		log.Printf("[outbox] cannot delete %s.json: %v", e.ID, err)
	}
}

// --- backoff ---------------------------------------------------------------

// outboxDelay is the wait ceiling after the given number of failed attempts
// (1-based): base, base*factor, ... capped.
func outboxDelay(attempts int) time.Duration {
	d := outboxBackoffBase
	for i := 1; i < attempts && d < outboxBackoffMax; i++ {
		d *= time.Duration(outboxBackoffFactor)
	}
	if d > outboxBackoffMax {
		d = outboxBackoffMax
	}
	return d
}

// jitter picks a random wait in [d/2, d], so many bridges (or many entries)
// that failed together do not retry together.
func jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	half := d / 2
	return half + time.Duration(mrand.Int63n(int64(d-half)+1))
}

// --- sending ---------------------------------------------------------------

// SendHistory queues a HistoryPayload for FoxTrack's bridge-history endpoint:
// it is written to disk, sent once now, and replayed until FoxTrack accepts
// it. It blocks no longer than that first attempt.
func SendHistory(apiKey, historyURL string, p HistoryPayload) {
	e := &outboxEntry{ID: newEntryID(), Payload: p, URL: historyURL, Created: time.Now(), apiKey: apiKey}
	ob.add(e)
	ob.persist(e)
	ob.attempt(e, true, false)
}

func (o *outbox) add(e *outboxEntry) {
	var dropped []*outboxEntry
	o.mu.Lock()
	for len(o.entries) >= outboxMaxEntries {
		var oldest *outboxEntry
		for _, x := range o.entries {
			if x.busy {
				continue
			}
			if oldest == nil || x.Created.Before(oldest.Created) {
				oldest = x
			}
		}
		if oldest == nil {
			break
		}
		delete(o.entries, oldest.ID)
		if oldest.timer != nil {
			oldest.timer.Stop()
		}
		dropped = append(dropped, oldest)
	}
	o.entries[e.ID] = e
	o.mu.Unlock()
	for _, d := range dropped {
		log.Printf("[outbox] OUTBOX FULL (%d entries): dropping the oldest history post, %s for %s from %s",
			outboxMaxEntries, d.Payload.Result, d.Payload.PrinterName, d.Created.Format(time.RFC3339))
		o.removeFile(d)
	}
}

func (o *outbox) token(e *outboxEntry, first bool) string {
	if first && e.apiKey != "" {
		return e.apiKey
	}
	if o.tokenFn != nil {
		return strings.TrimSpace(o.tokenFn())
	}
	return e.apiKey
}

// attempt sends e once. first marks the caller's own send (it uses the token
// the caller passed); probe lets it through while the token is refused.
func (o *outbox) attempt(e *outboxEntry, first, probe bool) outcome {
	o.mu.Lock()
	if e.busy {
		o.mu.Unlock()
		return outBusy
	}
	tok := o.token(e, first)
	if tok == "" {
		o.waiting = true
		o.mu.Unlock()
		return outWaiting
	}
	if o.refused != "" && !probe {
		if tok == o.refused {
			o.mu.Unlock()
			return outHeld
		}
		o.refused = "" // the token changed
	}
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	e.busy = true
	url, payload := e.URL, e.Payload
	o.mu.Unlock()

	oc, err := postHistory(tok, url, payload)

	o.mu.Lock()
	e.busy = false
	switch oc {
	case outOK, outSkipped:
		delete(o.entries, e.ID)
	case outRefused:
		o.refused = tok
		e.LastError = errString(err)
		e.Attempts++
		o.armProbeLocked()
	case outPermanent:
		e.LastError = errString(err)
		e.Attempts++
		e.Next = time.Now().Add(outboxPermanentEvery)
		o.scheduleLocked(e, outboxPermanentEvery)
	default:
		e.LastError = errString(err)
		e.Attempts++
		d := jitter(outboxDelay(e.Attempts))
		e.Next = time.Now().Add(d)
		o.scheduleLocked(e, d)
		log.Printf("[history] send failed for %s: %v; retrying in %s", payload.PrinterName, err, d.Round(time.Second))
	}
	o.mu.Unlock()

	switch oc {
	case outOK, outSkipped:
		o.removeFile(e)
	default:
		o.persist(e)
	}
	return oc
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (o *outbox) scheduleLocked(e *outboxEntry, d time.Duration) {
	if e.timer != nil {
		e.timer.Stop()
	}
	e.timer = o.afterLocked(d, func() {
		o.slots <- struct{}{}
		defer func() { <-o.slots }()
		o.attempt(e, false, false)
	})
}

// armProbeLocked makes sure one probe is due: while the token is refused only
// the oldest entry is tried, once per outboxProbeEvery.
func (o *outbox) armProbeLocked() {
	if o.probe != nil {
		return
	}
	o.probe = o.afterLocked(outboxProbeEvery, o.runProbe)
}

func (o *outbox) runProbe() {
	o.mu.Lock()
	o.probe = nil
	if o.refused == "" {
		o.mu.Unlock()
		return
	}
	var oldest *outboxEntry
	for _, e := range o.entries {
		if !e.busy && (oldest == nil || e.Created.Before(oldest.Created)) {
			oldest = e
		}
	}
	if oldest == nil {
		o.mu.Unlock()
		return
	}
	o.mu.Unlock()
	log.Printf("[outbox] probing FoxTrack with one history post (token was refused)")
	if o.attempt(oldest, false, true) != outRefused {
		// Anything but another refusal re-arms through accepted(); a transient
		// answer leaves refused set, so keep probing.
		o.mu.Lock()
		if o.refused != "" {
			o.armProbeLocked()
		}
		o.mu.Unlock()
	}
}

// replayAll sends every entry now, oldest first, one at a time. It stops at the
// first network failure (the rest wait on their own timers), at a refusal, and
// when there is no token.
func (o *outbox) replayAll() {
	o.replayMu.Lock()
	defer o.replayMu.Unlock()
	o.mu.Lock()
	list := make([]*outboxEntry, 0, len(o.entries))
	for _, e := range o.entries {
		list = append(list, e)
	}
	o.mu.Unlock()
	sort.Slice(list, func(i, j int) bool { return list[i].Created.Before(list[j].Created) })
	for i, e := range list {
		switch o.attempt(e, false, false) {
		case outRefused, outHeld, outWaiting:
			return
		case outTransient:
			o.mu.Lock()
			for _, rest := range list[i+1:] {
				if _, ok := o.entries[rest.ID]; ok && !rest.busy && rest.timer == nil {
					o.scheduleLocked(rest, jitter(outboxDelay(rest.Attempts+1)))
				}
			}
			o.mu.Unlock()
			return
		}
	}
}

// accepted is called when FoxTrack answered 2xx to a current-project call: any
// refusal is over, so the relay resumes and the outbox replays.
func (o *outbox) accepted() {
	clearRelayPause()
	o.mu.Lock()
	was := o.refused != ""
	o.refused = ""
	if o.probe != nil {
		o.probe.Stop()
		o.probe = nil
	}
	o.mu.Unlock()
	if was {
		log.Printf("[outbox] FoxTrack accepted a request again; replaying the outbox")
		o.goBG(o.replayAll)
	}
}

// tokenSaved is called when a FoxTrack token was saved. It replays when the
// current token differs from the refused one, or when entries were waiting for
// a token; saving unrelated settings (same token) does nothing.
func (o *outbox) tokenSaved() {
	o.mu.Lock()
	cur := ""
	if o.tokenFn != nil {
		cur = strings.TrimSpace(o.tokenFn())
	}
	replay := false
	if cur != "" && o.refused != "" && o.refused != cur {
		o.refused = ""
		replay = true
	}
	if cur != "" && o.waiting {
		o.waiting = false
		replay = true
	}
	if replay && o.probe != nil {
		o.probe.Stop()
		o.probe = nil
	}
	o.mu.Unlock()
	if replay {
		o.goBG(o.replayAll)
	}
}

// postHistory makes one POST and classifies the answer.
func postHistory(token, historyURL string, p HistoryPayload) (outcome, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return outTransient, err
	}
	req, err := http.NewRequest("POST", historyURL, bytes.NewBuffer(body))
	if err != nil {
		return outTransient, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := relayHTTPClient.Do(req)
	if err != nil {
		return outTransient, err
	}
	defer resp.Body.Close()
	respBody := readCappedBody(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := notePermanentReject(historyURL, resp.StatusCode, respBody, p.Serial, p.PrinterName)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return outRefused, fmt.Errorf("FoxTrack history endpoint returned HTTP %d", resp.StatusCode)
		case msg != "":
			return outPermanent, fmt.Errorf("%s", msg)
		}
		return outTransient, fmt.Errorf("FoxTrack history endpoint returned HTTP %d", resp.StatusCode)
	}
	if isCurrentProject(historyURL) {
		ob.accepted()
	}
	var reply struct {
		Skipped string `json:"skipped"`
	}
	if json.Unmarshal(respBody, &reply) == nil && reply.Skipped != "" {
		// A final answer: FoxTrack will answer the same every time, so the entry
		// is deleted. Only a missing printer is something the user can act on.
		log.Printf("[history] FoxTrack skipped the post for %s (%s): %s", p.PrinterName, p.FileName, reply.Skipped)
		if skippedMeansUnknownPrinter(reply.Skipped) {
			noteSkipped(historyURL, respBody, p.Serial, p.PrinterName) // raises the unknown_printer problem
		}
		return outSkipped, nil
	}
	log.Printf("[history] sent %s for %s (%s)", p.Result, p.PrinterName, p.FileName)
	return outOK, nil
}

func skippedMeansUnknownPrinter(reason string) bool {
	r := strings.ToLower(reason)
	for _, k := range []string{"unknown printer", "unknown device", "no device", "no printer", "printer not found", "device not found"} {
		if strings.Contains(r, k) {
			return true
		}
	}
	return false
}

// --- relay pause after a 401 ------------------------------------------------

// relayProbeEvery is how often one relay post is let through while a token is
// refused. A var for tests.
var relayProbeEvery = time.Hour

// relayPause records tokens the current project answered 401 for, with the
// time of the last post let through. While a token is in the map SendRelay
// sends nothing, except one probe per relayProbeEvery.
var relayPause = struct {
	sync.Mutex
	m map[string]time.Time
}{m: map[string]time.Time{}}

// relayAllowed reports whether a relay post with this token may go out now. It
// consumes the hourly probe.
func relayAllowed(token string) bool {
	relayPause.Lock()
	defer relayPause.Unlock()
	last, paused := relayPause.m[token]
	if !paused {
		return true
	}
	if time.Since(last) >= relayProbeEvery {
		relayPause.m[token] = time.Now()
		return true
	}
	return false
}

// relayIsPaused reports the pause without consuming a probe.
func relayIsPaused(token string) bool {
	relayPause.Lock()
	defer relayPause.Unlock()
	_, ok := relayPause.m[token]
	return ok
}

func pauseRelay(token string) {
	relayPause.Lock()
	_, was := relayPause.m[token]
	relayPause.m[token] = time.Now()
	relayPause.Unlock()
	if !was {
		log.Printf("[relay] FoxTrack refused the token (HTTP 401): pausing status posts, one probe per %s until a new token is saved", relayProbeEvery)
	}
}

func clearRelayPause() {
	relayPause.Lock()
	n := len(relayPause.m)
	if n > 0 {
		relayPause.m = map[string]time.Time{}
	}
	relayPause.Unlock()
	if n > 0 {
		log.Printf("[relay] FoxTrack accepted the token again: resuming status posts")
	}
}

// bgTimer is a time.AfterFunc whose callback is counted in the outbox's bgWG
// from the moment it is scheduled until it returns or is stopped.
type bgTimer struct {
	t  *time.Timer
	wg *sync.WaitGroup
}

// Stop cancels the callback if it has not started. One that already fired
// keeps its count until it returns, which is what stop waits for.
func (b *bgTimer) Stop() bool {
	if b == nil {
		return false
	}
	if b.t.Stop() {
		b.wg.Done()
		return true
	}
	return false
}

// afterLocked schedules fn after d, counted in bgWG. It returns nil once the
// outbox is stopped. The caller holds o.mu.
func (o *outbox) afterLocked(d time.Duration, fn func()) *bgTimer {
	if o.stopped {
		return nil
	}
	o.bgWG.Add(1)
	return &bgTimer{t: time.AfterFunc(d, func() {
		defer o.bgWG.Done()
		fn()
	}), wg: &o.bgWG}
}

// goBG runs fn on its own goroutine, counted in bgWG; not after stop.
func (o *outbox) goBG(fn func()) {
	o.mu.Lock()
	if o.stopped {
		o.mu.Unlock()
		return
	}
	o.bgWG.Add(1)
	o.mu.Unlock()
	go func() {
		defer o.bgWG.Done()
		fn()
	}()
}

// stop cancels every pending retry and probe, refuses new ones, and waits for
// callbacks already running and for in-flight disk writes. Used by tests (and
// safe for a shutdown): after it returns, nothing of this outbox runs.
func (o *outbox) stop() {
	o.mu.Lock()
	o.stopped = true
	for _, e := range o.entries {
		if e.timer != nil {
			e.timer.Stop()
			e.timer = nil
		}
	}
	if o.probe != nil {
		o.probe.Stop()
		o.probe = nil
	}
	o.mu.Unlock()
	o.bgWG.Wait()
	o.diskWG.Wait()
}
