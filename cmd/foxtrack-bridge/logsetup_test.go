package main

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"foxtrack-bridge/version"
)

// restoreLogging puts the process-wide logger and sinks back after a test.
func restoreLogging(t *testing.T) {
	t.Helper()
	oldOut, oldFlags, oldSink, oldCrash := log.Writer(), log.Flags(), logSink, setCrashOutputFn
	t.Cleanup(func() {
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
		logSink, setCrashOutputFn = oldSink, oldCrash
	})
}

func TestSetupLoggingWritesFileBeforeConfigLoads(t *testing.T) {
	restoreLogging(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	var crashFile string
	setCrashOutputFn = func(f *os.File, _ debug.CrashOptions) error { crashFile = f.Name(); return nil }
	log.SetOutput(os.Stderr) // not yet wired, as at the top of main

	setupLogging()

	// A config error logged before StartServer would load anything lands in the file.
	log.Printf("ERROR: config failed to load (probe)")
	b, err := os.ReadFile(filepath.Join(logsDir(), logFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "config failed to load (probe)") {
		t.Errorf("early line missing from bridge.log: %q", b)
	}
	if _, ok := log.Writer().(*logWriter); !ok {
		t.Error("the 500-line buffer / SSE writer is not installed")
	}
	logBufMu.Lock()
	last := logBuf[len(logBuf)-1]
	logBufMu.Unlock()
	if !strings.Contains(last, "(probe)") {
		t.Errorf("UI buffer did not get the line: %q", last)
	}
	if filepath.Base(crashFile) != crashFileName || filepath.Dir(crashFile) != logsDir() {
		t.Errorf("SetCrashOutput got %q, want <logs>/crash.log", crashFile)
	}
}

func TestSetupLoggingCarriesOnWhenFolderCannotBeMade(t *testing.T) {
	restoreLogging(t)
	base := t.TempDir()
	// FoxTrack-Bridge is a file, so <data dir>/logs cannot be created.
	os.WriteFile(filepath.Join(base, "FoxTrack-Bridge"), []byte("x"), 0o600)
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("HOME", base)
	setCrashOutputFn = func(*os.File, debug.CrashOptions) error { t.Error("crash output set without a folder"); return nil }
	setupLogging() // must not panic or exit
	if _, ok := log.Writer().(*logWriter); !ok {
		t.Error("the UI log writer must still be installed")
	}
}

func TestSetCrashOutputAppendsAndKeepsEarlierCrash(t *testing.T) {
	restoreLogging(t)
	path := filepath.Join(t.TempDir(), "crash.log")
	os.WriteFile(path, []byte("earlier crash\n"), 0o600)
	var got *os.File
	setCrashOutputFn = func(f *os.File, _ debug.CrashOptions) error {
		got = f
		_, err := f.WriteString("new crash\n")
		return err
	}
	if err := setCrashOutput(path); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("SetCrashOutput was not called")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "earlier crash\nnew crash\n" {
		t.Errorf("crash.log = %q, want the earlier crash kept", b)
	}
}

// A real fatal panic in a child process leaves a trace in crash.log.
func TestRealPanicLeavesCrashLog(t *testing.T) {
	if os.Getenv("FTB_CRASH_CHILD") != "" {
		if err := setCrashOutput(os.Getenv("FTB_CRASH_FILE")); err != nil {
			os.Exit(3)
		}
		panic("boom for the crash log")
	}
	crash := filepath.Join(t.TempDir(), "crash.log")
	os.WriteFile(crash, []byte("earlier crash\n"), 0o600)
	cmd := exec.Command(os.Args[0], "-test.run=^TestRealPanicLeavesCrashLog$")
	cmd.Env = append(os.Environ(), "FTB_CRASH_CHILD=1", "FTB_CRASH_FILE="+crash)
	_ = cmd.Run() // exits 2 by design
	b, _ := os.ReadFile(crash)
	if !strings.HasPrefix(string(b), "earlier crash\n") || !strings.Contains(string(b), "boom for the crash log") {
		t.Errorf("crash.log = %q", b)
	}
}

func TestStartLineHasVersionNotDevBuild(t *testing.T) {
	old := version.AppVersion
	version.AppVersion = "2.9.9"
	defer func() { version.AppVersion = old }()
	if got := startLine(); got != "FoxTrack Bridge 2.9.9 starting..." {
		t.Errorf("startLine = %q", got)
	}
}

func logFolderReq(method, remote string, hdr ...string) *http.Request {
	r := httptest.NewRequest(method, "/api/logs/folder", nil)
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	return r
}

func TestLogFolderRouteOpensOnlyForLoopback(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	oldOpen, oldVar := openFolderFn, version.AppBuildVariant
	defer func() { openFolderFn, version.AppBuildVariant = oldOpen, oldVar }()
	version.AppBuildVariant = ""
	var opened []string
	openFolderFn = func(dir string) error { opened = append(opened, dir); return nil }
	hostRefusedDocker := inDocker()

	// This computer: opens.
	w := httptest.NewRecorder()
	handleLogFolder(w, logFolderReq("POST", "127.0.0.1:5555"))
	if !hostRefusedDocker && (w.Code != 200 || len(opened) != 1 || opened[0] != logsDir()) {
		t.Errorf("loopback POST: code %d, opened %v", w.Code, opened)
	}

	opened = nil
	// Another machine, a reverse proxy on this one, and IPv6 LAN: refused, path still given.
	for _, r := range []*http.Request{
		logFolderReq("POST", "192.168.1.20:4000"),
		logFolderReq("POST", "127.0.0.1:5555", "X-Forwarded-For", "203.0.113.9"),
	} {
		w := httptest.NewRecorder()
		handleLogFolder(w, r)
		var body map[string]any
		json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusForbidden || len(opened) != 0 || body["path"] != logsDir() {
			t.Errorf("remote POST: code %d opened %v body %v", w.Code, opened, body)
		}
	}

	// Headless build: never opens, even from loopback.
	version.AppBuildVariant = "headless"
	w = httptest.NewRecorder()
	handleLogFolder(w, logFolderReq("POST", "127.0.0.1:5555"))
	if w.Code != http.StatusForbidden || len(opened) != 0 {
		t.Errorf("headless POST: code %d opened %v", w.Code, opened)
	}

	// GET tells the page whether to show Open or just the path.
	w = httptest.NewRecorder()
	handleLogFolder(w, logFolderReq("GET", "127.0.0.1:5555"))
	var info struct {
		Path    string `json:"path"`
		CanOpen bool   `json:"can_open"`
	}
	json.Unmarshal(w.Body.Bytes(), &info)
	if info.Path != logsDir() || info.CanOpen {
		t.Errorf("headless GET = %+v", info)
	}

	// Other methods: refused.
	w = httptest.NewRecorder()
	handleLogFolder(w, logFolderReq("DELETE", "127.0.0.1:5555"))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE code %d", w.Code)
	}
}

// Opening a folder needs the sign-in when a password is set: the route must
// never be listed as a public path.
func TestLogFolderRouteIsNotPublic(t *testing.T) {
	if isPublicPath("/api/logs/folder") {
		t.Error("/api/logs/folder must go through requireAuth")
	}
}
