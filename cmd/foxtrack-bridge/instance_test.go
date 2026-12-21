package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/internal/instancelock"
	"foxtrack-bridge/internal/lifecycle"
)

func fastInstanceTimings(t *testing.T) {
	t.Helper()
	pw, pr, pe := instanceProbeTimeout, instanceLockWait, instanceRetryEvery
	instanceProbeTimeout, instanceLockWait, instanceRetryEvery = 500*time.Millisecond, 600*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { instanceProbeTimeout, instanceLockWait, instanceRetryEvery = pw, pr, pe })
}

func portOfServer(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	p, _ := strconv.Atoi(u.Port())
	return p
}

func TestClaimInstanceFreeLockIsAcquired(t *testing.T) {
	fastInstanceTimings(t)
	d, err := claimInstance(t.TempDir(), 8080, localVersionURL)
	if err != nil || d.Action != instanceOwn || d.Lock == nil {
		t.Fatalf("got %+v, %v; want instanceOwn with a lock", d, err)
	}
	d.Lock.Release()
}

func TestClaimInstanceHeldAndAnsweringOpensExisting(t *testing.T) {
	fastInstanceTimings(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/version" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"version":"9.9.9"}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	// The other Bridge runs on the httptest port, which differs from ours.
	holder, err := instancelock.Acquire(dir, portOfServer(t, srv))
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	d, err := claimInstance(dir, 1, func(port int) string { return fmt.Sprintf("http://127.0.0.1:%d/api/version", port) })
	if err != nil || d.Action != instanceOpenExisting || d.Port != portOfServer(t, srv) {
		t.Fatalf("got %+v, %v; want instanceOpenExisting on port %d", d, err, portOfServer(t, srv))
	}
}

func TestClaimInstanceHeldNobodyAnswersIsBlocked(t *testing.T) {
	fastInstanceTimings(t)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	deadPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	dir := t.TempDir()
	holder, err := instancelock.Acquire(dir, deadPort)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()

	start := time.Now()
	d, err := claimInstance(dir, deadPort, localVersionURL)
	if err != nil || d.Action != instanceBlocked {
		t.Fatalf("got %+v, %v; want instanceBlocked", d, err)
	}
	if time.Since(start) < instanceLockWait {
		t.Errorf("gave up after %v, before the %v wait", time.Since(start), instanceLockWait)
	}
	if msg := instanceBlockedMessage(dir); !strings.Contains(msg, "Another FoxTrack Bridge is using the data folder "+dir) {
		t.Errorf("message = %q", msg)
	}
}

// An update restart: the old process releases the lock while the new one is
// still waiting for it.
func TestClaimInstanceWaitsForReleaseDuringRestart(t *testing.T) {
	fastInstanceTimings(t)
	dir := t.TempDir()
	holder, err := instancelock.Acquire(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		holder.Release()
	}()
	d, err := claimInstance(dir, 2, func(int) string { return "http://127.0.0.1:1/api/version" })
	if err != nil || d.Action != instanceOwn {
		t.Fatalf("got %+v, %v; want instanceOwn after the holder released", d, err)
	}
	d.Lock.Release()
}

func TestProbeBridgeRejectsNonBridge(t *testing.T) {
	fastInstanceTimings(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello") }))
	defer srv.Close()
	if probeBridge(srv.URL) {
		t.Fatal("a plain web server counted as a Bridge")
	}
}

func TestInstanceLockRestartHooks(t *testing.T) {
	lifecycle.Reset()
	t.Cleanup(lifecycle.Reset)
	dir := t.TempDir()
	l, err := instancelock.Acquire(dir, 8080)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	registerInstanceLockHooks(l)

	lifecycle.RunPreRestart(time.Second)
	other, err := instancelock.Acquire(dir, 8080)
	if err != nil {
		t.Fatalf("lock not released before the restart: %v", err)
	}
	other.Release()

	lifecycle.RunRestartAborted()
	if !l.Held() {
		t.Fatal("lock not taken back after the restart aborted")
	}
	if _, err := instancelock.Acquire(dir, 8080); err == nil {
		t.Fatal("lock free although the aborted restart should hold it")
	}
}

func TestParseDataDirFlagAndSetsConfigDir(t *testing.T) {
	port, dir, err := resolvePort([]string{"--data-dir", "/some/dir", "--port", "9191"}, 8080)
	if err != nil || port != 9191 || dir != "/some/dir" {
		t.Fatalf("got (%d, %q, %v)", port, dir, err)
	}
	_, dir, err = resolvePort([]string{"--data-dir=/x"}, 8080)
	if err != nil || dir != "/x" {
		t.Fatalf("got (%q, %v)", dir, err)
	}
	if _, _, err := resolvePort([]string{"--reset-password", "--data-dir", "/y"}, 8080); err != nil {
		t.Fatalf("--reset-password with --data-dir: %v", err)
	}
	t.Cleanup(func() { config.SetDataDir("") })
	config.SetDataDir(t.TempDir())
	if got := filepath.Dir(instancelock.Path(config.ConfigDir())); got != config.ConfigDir() {
		t.Fatalf("lock path not under ConfigDir: %s", got)
	}
}

func TestPortEnvValidationMessages(t *testing.T) {
	for _, v := range []string{"abc", "0", "70000", "-1"} {
		t.Setenv("FOXTRACK_BRIDGE_PORT", v)
		_, err := defaultPortFromEnv()
		want := fmt.Sprintf("FOXTRACK_BRIDGE_PORT is set to %q, which isn't a port number. Use 1 to 65535, or remove it to use 8080.", v)
		if err == nil || err.Error() != want {
			t.Errorf("%q: got %v, want %q", v, err, want)
		}
	}
	t.Setenv("FOXTRACK_BRIDGE_PORT", "65535")
	if p, err := defaultPortFromEnv(); err != nil || p != 65535 {
		t.Errorf("65535: got (%d, %v)", p, err)
	}
}

func TestStartupErrorPageAndFile(t *testing.T) {
	t.Cleanup(func() { config.SetDataDir("") })
	dir := t.TempDir()
	config.SetDataDir(dir)
	var tray string
	prev := onStartupError
	onStartupError = func(s string) { tray = s }
	t.Cleanup(func() { onStartupError = prev })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	listening := make(chan struct{})
	go func() { done <- serveStartupError(ln, "the config is <broken>", func() { close(listening) }) }()
	<-listening
	base := "http://" + ln.Addr().String()

	get := func(path string) (int, string, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
	}
	code, ct, body := get("/")
	if code != http.StatusServiceUnavailable || !strings.HasPrefix(ct, "text/html") || !strings.Contains(body, "the config is &lt;broken&gt;") {
		t.Errorf("page: %d %s %q", code, ct, body)
	}
	code, ct, body = get("/api/printers")
	if code != http.StatusServiceUnavailable || !strings.HasPrefix(ct, "application/json") || !strings.Contains(body, `"error":"the config is `) {
		t.Errorf("api: %d %s %q", code, ct, body)
	}
	if code, _, body = get("/api/version"); code != 200 || !strings.Contains(body, `"version"`) {
		t.Errorf("version: %d %q", code, body)
	}
	if !probeBridge(base + "/api/version") {
		t.Error("a second Bridge could not recognise the error-page Bridge")
	}

	b, err := os.ReadFile(filepath.Join(dir, startupErrorFile))
	if err != nil || !strings.Contains(string(b), "the config is <broken>") {
		t.Fatalf("startup-error.txt = %q, %v", b, err)
	}
	if _, err := time.Parse(time.RFC3339, strings.Fields(string(b))[0]); err != nil {
		t.Errorf("no timestamp: %v", err)
	}
	if tray != "the config is <broken>" {
		t.Errorf("tray reason = %q", tray)
	}

	clearStartupError()
	if _, err := os.Stat(filepath.Join(dir, startupErrorFile)); !os.IsNotExist(err) {
		t.Error("startup-error.txt not removed")
	}
	ln.Close()
	<-done
}

// An unreadable config no longer kills the process: StartServer serves the
// error page and writes startup-error.txt.
func TestStartServerUnreadableConfigServesErrorPage(t *testing.T) {
	t.Cleanup(func() { config.SetDataDir("") })
	dir := t.TempDir()
	config.SetDataDir(dir)
	// A directory where config.json should be: unreadable, not corrupt.
	if err := os.Mkdir(filepath.Join(dir, "config.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	listening := make(chan struct{})
	go func() { _ = StartServer(port, func() { close(listening) }) }()
	select {
	case <-listening:
	case <-time.After(5 * time.Second):
		t.Fatal("StartServer did not serve the error page")
	}
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/api/status", port))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d", resp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(dir, startupErrorFile)); err != nil {
		t.Errorf("startup-error.txt: %v", err)
	}
}
