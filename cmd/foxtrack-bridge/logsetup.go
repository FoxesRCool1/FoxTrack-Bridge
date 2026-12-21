package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"

	"foxtrack-bridge/config"
	"foxtrack-bridge/internal/logging"
	"foxtrack-bridge/version"
)

const (
	logFileName   = "bridge.log"
	crashFileName = "crash.log"
	logMaxBytes   = 5 << 20 // per file; bridge.log, bridge.log.1, bridge.log.2
	logKeepFiles  = 3
)

// logSink is where installLogWriter sends every line besides the dashboard's
// own buffer: stderr, plus the log file once setupLogging has opened it.
var logSink io.Writer = os.Stderr

// logsDir is <data dir>/logs. The data dir is config.ConfigDir (BW3 lets
// --data-dir override it there), so the logs follow it.
func logsDir() string { return filepath.Join(config.ConfigDir(), "logs") }

// bestEffortTee writes to every writer and never fails: a Windows GUI build
// has no valid stderr, and that must not stop the file from getting the line.
type bestEffortTee []io.Writer

func (t bestEffortTee) Write(p []byte) (int, error) {
	for _, w := range t {
		_, _ = w.Write(p)
	}
	return len(p), nil
}

// installLogWriter routes the standard logger through logWriter (the 500-line
// buffer and the SSE stream) into logSink. Safe to call again.
func installLogWriter() {
	if _, ok := log.Writer().(*logWriter); ok {
		return
	}
	log.SetOutput(&logWriter{underlying: logSink})
	log.SetFlags(log.LstdFlags)
}

// setupLogging runs first in main, before the config loads, so a config error
// lands in the file. It never stops the Bridge: when the folder cannot be made
// or written, it logs one line saying why and carries on without a file.
func setupLogging() {
	dir := logsDir()
	rot, err := logging.NewRotator(filepath.Join(dir, logFileName), logMaxBytes, logKeepFiles)
	if err == nil {
		logSink = bestEffortTee{rot, os.Stderr}
	}
	installLogWriter()
	if err != nil {
		log.Printf("[logging] no log file: could not use %s (%v); carrying on without one", dir, err)
		return
	}
	if err := setCrashOutput(filepath.Join(dir, crashFileName)); err != nil {
		log.Printf("[logging] no crash log: could not use %s (%v)", filepath.Join(dir, crashFileName), err)
	}
}

// setCrashOutputFn is debug.SetCrashOutput; a test swaps it.
var setCrashOutputFn = debug.SetCrashOutput

// setCrashOutput sends a fatal panic's trace to path as well as stderr, so a
// windowsgui build (no stderr) still leaves one. The file is appended to: an
// earlier crash is never truncated. The runtime keeps its own copy of the
// handle, so closing ours is fine.
func setCrashOutput(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	return setCrashOutputFn(f, debug.CrashOptions{})
}

// startLine is the first line of a run: the real version, not a build label.
func startLine() string { return "FoxTrack Bridge " + version.AppVersion + " starting..." }

// folderOpenSupported: a headless build or a container has no file manager on
// the screen the person is looking at, so nothing is opened there.
func folderOpenSupported() bool {
	return version.AppBuildVariant != "headless" && !inDocker()
}

// openFolderFn opens dir in the file manager; a test swaps it.
var openFolderFn = openFolder

func openFolder(dir string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("explorer", dir)
	case "darwin":
		cmd = exec.Command("open", dir)
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }() // explorer exits 1 on success; just reap it
	return nil
}

// handleLogFolder: GET says where the log files are and whether this request
// may open the folder; POST opens it. Opening a folder on the host is only for
// a client on that computer (loopbackClient: no forwarding header, loopback
// address), so another machine, or a reverse proxy, gets the path as text.
// requireAuth has already asked for a session or token when a password is set.
func handleLogFolder(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	dir := logsDir()
	canOpen := folderOpenSupported() && loopbackClient(r)
	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(map[string]any{"path": dir, "can_open": canOpen})
	case http.MethodPost:
		if !canOpen {
			w.WriteHeader(http.StatusForbidden)
			json.NewEncoder(w).Encode(map[string]any{
				"error":    "The log folder can only be opened on the computer the Bridge runs on.",
				"path":     dir,
				"can_open": false,
			})
			return
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			log.Printf("[logging] could not make the log folder %s: %v", dir, err)
			writeErr(w, http.StatusInternalServerError, "The log folder could not be opened.")
			return
		}
		if err := openFolderFn(dir); err != nil {
			log.Printf("[logging] could not open the log folder %s: %v", dir, err)
			writeErr(w, http.StatusInternalServerError, "The log folder could not be opened.")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "path": dir})
	case http.MethodOptions:
	default:
		w.Header().Set("Allow", "GET, POST")
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
