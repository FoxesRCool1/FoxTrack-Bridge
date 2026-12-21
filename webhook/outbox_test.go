package webhook

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/history"
)

// freshOutbox gives the test its own config folder, empty outbox, long
// backoffs (so nothing retries behind the test's back) and puts everything back.
func freshOutbox(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	stopOutbox(ob)
	old := ob
	ob = newOutbox()
	oBase, oMax, oProbe, oPerm, oRelay := outboxBackoffBase, outboxBackoffMax, outboxProbeEvery, outboxPermanentEvery, relayProbeEvery
	outboxBackoffBase, outboxBackoffMax = time.Hour, time.Hour
	clearRelayPause()
	resetRelayHealth(t)
	t.Cleanup(func() {
		stopOutbox(ob)
		// The package's own outbox was only paused for this test.
		old.mu.Lock()
		old.stopped = false
		old.mu.Unlock()
		ob = old
		outboxBackoffBase, outboxBackoffMax, outboxProbeEvery, outboxPermanentEvery, relayProbeEvery = oBase, oMax, oProbe, oPerm, oRelay
		clearRelayPause()
	})
}

// outboxServer is useTestServer for outbox tests: the returned restore stops
// the outbox first and waits for any probe or retry already running, so the
// client and URLs are never swapped back under a callback that is reading them.
func outboxServer(t *testing.T, srv *httptest.Server) func() {
	t.Helper()
	restore := useTestServer(t, srv)
	return func() {
		stopOutbox(ob)
		restore()
	}
}

// stopOutbox stops o and waits for any timer callback or replay that already
// started, so test cleanup never restores globals under a running callback.
func stopOutbox(o *outbox) { o.stop() }

// restart simulates a process restart: all in-memory state is gone, the files
// stay.
func restart(tokenFn func() string) {
	stopOutbox(ob)
	ob = newOutbox()
	ob.tokenFn = tokenFn
	ob.load()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func outboxFiles(t *testing.T) int {
	t.Helper()
	files, _ := os.ReadDir(outboxDir())
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f.Name(), ".json") {
			n++
		}
	}
	return n
}

var testPayload = HistoryPayload{Type: "print_complete", PrinterName: "P1", Serial: "S1", FileName: "a.gcode", Result: "finished"}

func TestOutbox_SurvivesRestart(t *testing.T) {
	freshOutbox(t)
	var up atomic.Bool
	var delivered atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		delivered.Add(1)
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()

	SendHistory("tok", srv.URL, testPayload)
	if OutboxPending() != 1 || outboxFiles(t) != 1 {
		t.Fatalf("pending=%d files=%d, want 1 and 1", OutboxPending(), outboxFiles(t))
	}

	restart(func() string { return "tok" })
	if OutboxPending() != 1 {
		t.Fatalf("reload found %d entries, want 1", OutboxPending())
	}
	up.Store(true)
	ob.replayAll()
	if delivered.Load() != 1 || OutboxPending() != 0 || outboxFiles(t) != 0 {
		t.Fatalf("delivered=%d pending=%d files=%d, want 1, 0, 0", delivered.Load(), OutboxPending(), outboxFiles(t))
	}
	ob.replayAll()
	if delivered.Load() != 1 {
		t.Fatalf("delivered %d times, want exactly once", delivered.Load())
	}
}

func TestOutbox_RefusedKeepsEntryAndTokenChangeReplays(t *testing.T) {
	freshOutbox(t)
	var hits atomic.Int32
	var got atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		got.Store(r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") != "Bearer new" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()

	var tmu sync.Mutex
	cur := "old"
	ob.tokenFn = func() string { tmu.Lock(); defer tmu.Unlock(); return cur }

	SendHistory("old", srv.URL, testPayload)
	if hits.Load() != 1 || OutboxPending() != 1 || outboxFiles(t) != 1 {
		t.Fatalf("hits=%d pending=%d files=%d, want 1,1,1", hits.Load(), OutboxPending(), outboxFiles(t))
	}
	ob.replayAll() // same token: held, no request
	ob.tokenSaved()
	time.Sleep(30 * time.Millisecond)
	if hits.Load() != 1 {
		t.Fatalf("a refused token was retried: %d hits", hits.Load())
	}
	tmu.Lock()
	cur = "new"
	tmu.Unlock()
	UseToken("new")
	waitFor(t, "replay with the new token", func() bool { return OutboxPending() == 0 })
	if got.Load() != "Bearer new" {
		t.Fatalf("replay used %v, want the current token", got.Load())
	}
	if outboxFiles(t) != 0 {
		t.Fatal("entry file left behind after delivery")
	}
}

func TestOutbox_RefusedProbesOneEntry(t *testing.T) {
	freshOutbox(t)
	outboxProbeEvery = 20 * time.Millisecond
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()
	ob.tokenFn = func() string { return "tok" }

	SendHistory("tok", srv.URL, testPayload)
	SendHistory("tok", srv.URL, testPayload) // held: no request
	if hits.Load() != 1 || OutboxPending() != 2 {
		t.Fatalf("hits=%d pending=%d, want 1 and 2", hits.Load(), OutboxPending())
	}
	waitFor(t, "a probe", func() bool { return hits.Load() >= 2 })
	time.Sleep(60 * time.Millisecond)
	if OutboxPending() != 2 {
		t.Fatal("a refused entry was dropped")
	}
}

func TestOutbox_SkippedIsFinal(t *testing.T) {
	freshOutbox(t)
	var mu sync.Mutex
	reason := `{"ok":false,"skipped":"workspace is on the Free plan"}`
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusAccepted)
		mu.Lock()
		defer mu.Unlock()
		w.Write([]byte(reason))
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()

	SendHistory("tok", srv.URL, testPayload)
	if OutboxPending() != 0 || outboxFiles(t) != 0 || hits.Load() != 1 {
		t.Fatalf("pending=%d files=%d hits=%d, want 0,0,1", OutboxPending(), outboxFiles(t), hits.Load())
	}
	if p := RelayHealth(); p != nil {
		t.Fatalf("a Free-plan skip must not raise a dashboard problem, got %+v", p)
	}

	mu.Lock()
	reason = `{"ok":false,"skipped":"unknown printer"}`
	mu.Unlock()
	SendHistory("tok", srv.URL, testPayload)
	if OutboxPending() != 0 {
		t.Fatal("unknown-printer skip was kept")
	}
	if p := RelayHealth(); p == nil || p.Kind != "unknown_printer" {
		t.Fatalf("expected an unknown_printer problem, got %+v", p)
	}
}

func TestOutbox_PermanentRejectKept(t *testing.T) {
	freshOutbox(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()
	SendHistory("tok", srv.URL, testPayload)
	if OutboxPending() != 1 {
		t.Fatal("a rejected entry must be kept")
	}
	if p := RelayHealth(); p == nil || p.Kind != "rejected" {
		t.Fatalf("expected the rejected problem, got %+v", p)
	}
}

func TestOutbox_FullDiskKeepsInMemory(t *testing.T) {
	freshOutbox(t)
	// A regular file where the outbox folder should be: every write fails.
	if err := os.MkdirAll(config.ConfigDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config.ConfigDir(), "outbox"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var up atomic.Bool
	var delivered atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		delivered.Add(1)
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()
	ob.tokenFn = func() string { return "tok" }

	SendHistory("tok", srv.URL, testPayload)
	if OutboxPending() != 1 {
		t.Fatal("entry must stay in memory when the disk write fails")
	}
	up.Store(true)
	ob.replayAll()
	if delivered.Load() != 1 || OutboxPending() != 0 {
		t.Fatalf("delivered=%d pending=%d", delivered.Load(), OutboxPending())
	}
}

func TestOutbox_EmptyTokenWaitsThenSends(t *testing.T) {
	freshOutbox(t)
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	defer outboxServer(t, srv)()
	tok := ""
	var mu sync.Mutex
	ob.tokenFn = func() string { mu.Lock(); defer mu.Unlock(); return tok }
	e := &outboxEntry{ID: newEntryID(), Payload: testPayload, URL: srv.URL, Created: time.Now()}
	ob.add(e)
	ob.persist(e)
	ob.replayAll()
	if hits.Load() != 0 || OutboxPending() != 1 {
		t.Fatalf("hits=%d pending=%d, want 0 and 1", hits.Load(), OutboxPending())
	}
	mu.Lock()
	tok = "tok"
	mu.Unlock()
	UseToken("tok")
	waitFor(t, "delivery after a token appears", func() bool { return OutboxPending() == 0 })
}

func TestOutbox_CorruptFileKept(t *testing.T) {
	freshOutbox(t)
	if err := os.MkdirAll(outboxDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(outboxDir(), "x.json")
	os.WriteFile(bad, []byte("{not json"), 0o600)
	ob.load()
	if _, err := os.Stat(bad + ".corrupt"); err != nil {
		t.Fatalf("corrupt file was not preserved: %v", err)
	}
}

func TestOutbox_BoundDropsOldest(t *testing.T) {
	freshOutbox(t)
	old := outboxMaxEntries
	outboxMaxEntries = 3
	defer func() { outboxMaxEntries = old }()
	var first string
	for i := 0; i < 5; i++ {
		e := &outboxEntry{ID: newEntryID(), Payload: testPayload, URL: "https://x.invalid", Created: time.Now().Add(time.Duration(i) * time.Second)}
		if i == 0 {
			first = e.ID
		}
		ob.add(e)
		ob.persist(e)
	}
	if OutboxPending() != 3 {
		t.Fatalf("pending = %d, want 3", OutboxPending())
	}
	ob.mu.Lock()
	_, kept := ob.entries[first]
	ob.mu.Unlock()
	if kept {
		t.Fatal("the oldest entry should have been dropped")
	}
	if outboxFiles(t) != 3 {
		t.Fatalf("files = %d, want 3", outboxFiles(t))
	}
}

func TestOutbox_JitterBounds(t *testing.T) {
	for _, d := range []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Minute} {
		var min, max = d, time.Duration(0)
		for i := 0; i < 2000; i++ {
			j := jitter(d)
			if j < d/2 || j > d {
				t.Fatalf("jitter(%v) = %v outside [d/2, d]", d, j)
			}
			if j < min {
				min = j
			}
			if j > max {
				max = j
			}
		}
		if max-min < d/10 {
			t.Errorf("jitter(%v) barely varies: %v..%v", d, min, max)
		}
	}
}

func TestOutbox_DelayGrowsAndCaps(t *testing.T) {
	oBase, oMax := outboxBackoffBase, outboxBackoffMax
	outboxBackoffBase, outboxBackoffMax = 2*time.Second, 30*time.Minute
	defer func() { outboxBackoffBase, outboxBackoffMax = oBase, oMax }()
	if outboxDelay(1) != 2*time.Second || outboxDelay(2) != 8*time.Second || outboxDelay(3) != 32*time.Second {
		t.Errorf("delays = %v %v %v", outboxDelay(1), outboxDelay(2), outboxDelay(3))
	}
	if outboxDelay(50) != 30*time.Minute {
		t.Errorf("late delay = %v, want the cap", outboxDelay(50))
	}
}

// A replay must only send: it never goes through the history package, so
// Spoolman is not charged and alerts are not raised a second time.
func TestOutbox_ReplayDoesNotTouchHistory(t *testing.T) {
	freshOutbox(t)
	var appended atomic.Int32
	history.OnAppend(func(history.Record) { appended.Add(1) })

	var up atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()
	SendHistory("tok", srv.URL, testPayload)
	restart(func() string { return "tok" })
	up.Store(true)
	ob.replayAll()
	time.Sleep(50 * time.Millisecond) // OnAppend listeners run on their own goroutine
	if OutboxPending() != 0 || appended.Load() != 0 {
		t.Fatalf("pending=%d appended=%d, want 0 and 0", OutboxPending(), appended.Load())
	}
	src, err := os.ReadFile("outbox.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "foxtrack-bridge/history") {
		t.Fatal("outbox.go must not import the history package")
	}
}

func TestRelay_PausedAfter401ResumesWithNewToken(t *testing.T) {
	freshOutbox(t)
	relayProbeEvery = time.Hour
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()
	defer outboxServer(t, srv)()

	if err := SendRelay("bad", srv.URL, "S1", "P1", RelayPayload{}); err == nil {
		t.Fatal("the first 401 should be reported")
	}
	for i := 0; i < 5; i++ {
		if err := SendRelay("bad", srv.URL, "S1", "P1", RelayPayload{}); err != nil {
			t.Fatalf("a paused relay must be quiet, got %v", err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1: nothing may be sent after a 401", hits.Load())
	}

	// The hourly probe.
	relayProbeEvery = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	if err := SendRelay("bad", srv.URL, "S1", "P1", RelayPayload{}); err == nil || hits.Load() != 2 {
		t.Fatalf("probe: err=%v hits=%d", err, hits.Load())
	}
	relayProbeEvery = time.Hour

	// A new token goes straight through and lifts the pause for everyone.
	UseToken("good")
	if err := SendRelay("good", srv.URL, "S1", "P1", RelayPayload{}); err != nil {
		t.Fatal(err)
	}
	if relayIsPaused("bad") {
		t.Fatal("a successful post must end the pause")
	}
	before := hits.Load()
	SendRelay("bad", srv.URL, "S1", "P1", RelayPayload{})
	if hits.Load() != before+1 {
		t.Fatal("relay did not resume after a success")
	}
}

func TestRelay_PauseIgnoresLegacyProject(t *testing.T) {
	freshOutbox(t)
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	oldClient := relayHTTPClient
	relayHTTPClient = srv.Client()
	defer func() { relayHTTPClient = oldClient }()
	for i := 0; i < 3; i++ {
		SendRelay("legacy", srv.URL, "S", "P", RelayPayload{}) // srv.URL is not a current-project URL
	}
	if hits.Load() != 3 {
		t.Fatalf("legacy posts must not be paused, hits=%d", hits.Load())
	}
}
