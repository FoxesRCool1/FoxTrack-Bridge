//go:build headless

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/webhook"
)

// foxServer counts GETs with and without check=1 and answers like the server
// whose version is set.
type foxServer struct {
	*httptest.Server
	plainGets, checkGets, posts atomic.Int32
	oldServer                   bool // answers a check GET like a plain one
}

func newFoxServer(t *testing.T) *foxServer {
	t.Helper()
	f := &foxServer{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			f.posts.Add(1)
			w.Write([]byte(`{"ok":true}`))
			return
		}
		if r.URL.Query().Get("check") == "1" {
			f.checkGets.Add(1)
			if !f.oldServer {
				w.Write([]byte(`{"ok":true,"check":true,"commands":[]}`))
				return
			}
		} else {
			f.plainGets.Add(1)
		}
		w.Write([]byte(`{"commands":[{"id":"pending-1","external_id":"Voron","command":"pause"}]}`))
	}))
	old := webhook.BridgeCommandsURLV2
	webhook.BridgeCommandsURLV2 = f.URL
	t.Cleanup(func() { webhook.BridgeCommandsURLV2 = old; f.Close() })
	configMutex.Lock()
	oldCfg := configStore
	configStore = &config.Config{FoxTrack2APIKey: "ftb_test"}
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = oldCfg; configMutex.Unlock() })
	return f
}

func runCheck(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	handleFoxTrackCheck(rec, httptest.NewRequest("GET", "/api/foxtrack/check", nil))
	var out struct{ State string }
	if rec.Code != 200 || json.NewDecoder(rec.Body).Decode(&out) != nil {
		t.Fatalf("code %d body %s", rec.Code, rec.Body)
	}
	return out.State
}

// The link check asks for check=1 only: it never makes the plain GET that
// hands out commands, so a pending command stays for the poll.
func TestLinkCheck_NeverCallsThePlainGet(t *testing.T) {
	f := newFoxServer(t)
	for i := 0; i < 3; i++ {
		if s := runCheck(t); s != "ok" {
			t.Fatalf("state %q", s)
		}
	}
	if f.checkGets.Load() != 3 || f.plainGets.Load() != 0 {
		t.Fatalf("check GETs %d, plain GETs %d", f.checkGets.Load(), f.plainGets.Load())
	}
	// The command is still there for the poll to take.
	reply, err := fetchBridgeCommands("ftb_test")
	if err != nil || len(reply.Commands) != 1 || f.plainGets.Load() != 1 {
		t.Fatalf("poll got %v, %v (plain GETs %d)", reply.Commands, err, f.plainGets.Load())
	}
}

// A server from before check mode answers with its command list and no
// "check":true. That is "ok", and nothing in the list is run, acked or seen.
func TestLinkCheck_OldServerReplyRunsNothing(t *testing.T) {
	e := newPrintEnv(t)
	_ = e
	f := newFoxServer(t)
	f.oldServer = true
	if s := runCheck(t); s != "ok" {
		t.Fatalf("state %q", s)
	}
	printJobs.wg.Wait()
	if f.posts.Load() != 0 || printJobs.hasSeen("pending-1") || printJobs.pendingWork() != 0 {
		t.Fatalf("the check touched a command: posts %d, seen %v", f.posts.Load(), printJobs.hasSeen("pending-1"))
	}
}

func TestLinkCheck_ErrorsKeepTheirMeaning(t *testing.T) {
	status := 200
	fox := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("check") != "1" {
			t.Errorf("plain GET from the link check")
		}
		w.WriteHeader(status)
	}))
	defer fox.Close()
	old := webhook.BridgeCommandsURLV2
	webhook.BridgeCommandsURLV2 = fox.URL
	t.Cleanup(func() { webhook.BridgeCommandsURLV2 = old })
	configMutex.Lock()
	oldCfg := configStore
	configStore = &config.Config{FoxTrack2APIKey: "ftb_test"}
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = oldCfg; configMutex.Unlock() })
	for code, want := range map[int]string{200: "ok", 401: "bad_token", 403: "plan", 500: "error"} {
		status = code
		if s := runCheck(t); s != want {
			t.Fatalf("HTTP %d: %q, want %q", code, s, want)
		}
	}
}

// --- seen commands on disk ------------------------------------------------

func freshTracker(dir string) *printJobTracker {
	t := &printJobTracker{seen: map[string]time.Time{}, failed: map[string]bool{}, busy: map[string]bool{}, inUse: map[string]int{}}
	t.loadSeen(dir)
	return t
}

func TestSeenCommands_SurviveARestart(t *testing.T) {
	dir := t.TempDir()
	a := freshTracker(dir)
	a.markSeen("q1")
	a.markFailed("p1")
	b := freshTracker(dir) // the restart
	if !b.hasSeen("q1") || !b.hasSeen("p1") || !b.hasFailed("p1") || b.hasFailed("q1") {
		t.Fatalf("seen after restart: %v failed %v", b.seen, b.failed)
	}
}

func TestSeenCommands_DropAfter24Hours(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-25 * time.Hour)
	fresh := time.Now().Add(-23 * time.Hour)
	data, _ := json.Marshal(seenFile{Seen: map[string]seenEntry{"old": {At: old}, "fresh": {At: fresh}}})
	if err := os.WriteFile(filepath.Join(dir, "seen-commands.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	b := freshTracker(dir)
	if b.hasSeen("old") || !b.hasSeen("fresh") {
		t.Fatalf("seen = %v", b.seen)
	}
}

func TestSeenCommands_UnreadableFileIsKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seen-commands.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	b := freshTracker(dir)
	if b.hasSeen("x") {
		t.Fatal("garbage was read as ids")
	}
	if got, _ := os.ReadFile(path); string(got) != "{not json" {
		t.Fatalf("the file was changed: %q", got)
	}
}

// A quick command that ran before a restart does not run again when FoxTrack
// re-offers it.
func TestQuickCommand_NotRunAgainAfterRestart(t *testing.T) {
	e := newPrintEnv(t)
	external, pauses := quickPrinter(t, e)
	dir := t.TempDir()
	printJobs.loadSeen(dir)
	cmd := bridgeCommand{ID: "q1", ExternalID: external, Command: "pause"}
	startQuickCommand("test-key", cmd)
	printJobs.wg.Wait()
	printJobs = freshTracker(dir) // the restart
	startQuickCommand("test-key", cmd)
	printJobs.wg.Wait()
	if pauses.Load() != 1 {
		t.Fatalf("paused %d times, want 1; events = %v", pauses.Load(), e.snapshot())
	}
}

// print_file refused after a restart is still answered failed, never run.
func TestPrintFile_FailedOutcomeSurvivesARestart(t *testing.T) {
	e := newPrintEnv(t)
	dir := t.TempDir()
	printJobs.loadSeen(dir)
	e.runningHTTP = http.StatusInternalServerError
	cmd := e.command("c1", "Voron", "gcode", nil)
	e.poll(cmd)
	printJobs = freshTracker(dir)
	e.runningHTTP = 0
	e.poll(cmd)
	if e.count("upload:") != 0 || e.count("ack:failed:"+errBridgeAckFailed) != 2 {
		t.Fatalf("events = %v", e.snapshot())
	}
}

// print_printer_file also starts a print, so it gets the same rule.
func TestPrintPrinterFile_Running5xxFailsAndNeverRuns(t *testing.T) {
	e := newPrintEnv(t)
	e.runningHTTP = http.StatusInternalServerError
	cmd := bridgeCommand{ID: "pp1", ExternalID: "Voron", Command: "print_printer_file", Args: map[string]interface{}{"path": "a.gcode"}}
	startFilesCommand("test-key", cmd)
	printJobs.wg.Wait()
	if got := strings.Join(e.snapshot(), "|"); got != "ack:failed:"+errBridgeAckFailed {
		t.Fatalf("events = %s", got)
	}
}

func TestPendingWork_CountsAcksAndJobs(t *testing.T) {
	newPrintEnv(t)
	if printJobs.pendingWork() != 0 || !waitForIdleBeforeRestart(time.Millisecond) {
		t.Fatal("an idle Bridge reported pending work")
	}
	printJobs.begin()
	if printJobs.pendingWork() != 1 || waitForIdleBeforeRestart(10*time.Millisecond) {
		t.Fatal("pending work not seen")
	}
	printJobs.end()
	if printJobs.pendingWork() != 0 {
		t.Fatal("work not released")
	}
}

// --- control ---------------------------------------------------------------

// A cross-origin control request stops nothing; the dashboard's own calls, by
// id or by name, and scripts with no Origin go through.
func TestControl_CrossOriginRefusedSameOriginAndScriptsAllowed(t *testing.T) {
	configMutex.Lock()
	oldCfg := configStore
	configStore = &config.Config{Printers: []config.Printer{{ID: "p-1", Name: "Shelf", Serial: "01P00SHELF", IP: "192.0.2.10", LANCode: "12345678"}}}
	configMutex.Unlock()
	t.Cleanup(func() { configMutex.Lock(); configStore = oldCfg; configMutex.Unlock() })

	do := func(key, origin string) int {
		r := httptest.NewRequest("POST", "http://192.168.1.10:8080/api/control/"+url.PathEscape(key)+"/stop", strings.NewReader("{}"))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		handleControl(w, r)
		return w.Code
	}
	if c := do("p-1", "https://foxtrack.studio"); c != 403 {
		t.Fatalf("FoxTrack origin by id: %d", c)
	}
	if c := do("Shelf", "https://foxtrack.studio"); c != 403 {
		t.Fatalf("FoxTrack origin by name: %d", c)
	}
	// Past the guard the request reaches the printer layer: no MQTT session
	// here, so it fails there with 400, not with the origin refusal.
	for _, c := range []struct{ key, origin string }{
		{"p-1", "http://192.168.1.10:8080"}, {"Shelf", "http://192.168.1.10:8080"}, {"p-1", ""}, {"Shelf", ""},
	} {
		if code := do(c.key, c.origin); code == 403 {
			t.Fatalf("%q from %q was refused", c.key, c.origin)
		}
	}
}

// --- fix pass ---------------------------------------------------------------

// A busy skip must not stop auto-update for good: the next pass restarts into
// the staged update without installing again.
func TestApplyStagedUpdate_SkipThenRestartOnTheNextPass(t *testing.T) {
	newPrintEnv(t)
	oldRestart, oldExit := updateRestart, exitAfterUpdate
	restarts, exits := 0, 0
	updateRestart = func() error { restarts++; return nil }
	exitAfterUpdate = func() { exits++ }
	t.Cleanup(func() { updateRestart, exitAfterUpdate = oldRestart, oldExit })

	printJobs.begin() // a print job is running
	if applyStagedUpdate(10*time.Millisecond) || restarts != 0 {
		t.Fatalf("restarted while busy (restarts %d)", restarts)
	}
	printJobs.end()
	if !applyStagedUpdate(10*time.Millisecond) || restarts != 1 || exits != 1 {
		t.Fatalf("next pass: restarts %d, exits %d", restarts, exits)
	}
}

// A quick command whose result never reached FoxTrack (restart mid-ack) is
// not run again, and its stored result is posted when it is re-offered.
func TestQuickCommand_ResultIsReportedAfterARestart(t *testing.T) {
	e := newPrintEnv(t)
	external, pauses := quickPrinter(t, e)
	dir := t.TempDir()
	printJobs.loadSeen(dir)
	e.mu.Lock()
	e.ackFail["done"] = 100 // the ack never lands before the "restart"
	e.mu.Unlock()
	printAckBackoff = nil
	cmd := bridgeCommand{ID: "q9", ExternalID: external, Command: "pause"}
	startQuickCommand("test-key", cmd)
	printJobs.wg.Wait()
	if _, ok := printJobs.storedResult("q9"); !ok {
		t.Fatal("result was dropped though no ack landed")
	}

	printJobs = freshTracker(dir) // the restart
	printAckBackoff = []time.Duration{time.Millisecond}
	e.mu.Lock()
	e.ackFail["done"] = 0
	e.mu.Unlock()
	startQuickCommand("test-key", cmd) // re-offered
	printJobs.wg.Wait()
	if pauses.Load() != 1 || e.count("ack:done") != 1 {
		t.Fatalf("paused %d times; events = %v", pauses.Load(), e.snapshot())
	}
	if _, ok := printJobs.storedResult("q9"); ok {
		t.Fatal("result kept after the ack landed")
	}
}
