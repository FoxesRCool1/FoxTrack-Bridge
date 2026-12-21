package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"foxtrack-bridge/internal/lifecycle"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"foxtrack-bridge/backup"
	"foxtrack-bridge/capture"
	"foxtrack-bridge/config"
	"foxtrack-bridge/costs"
	"foxtrack-bridge/history"
	"foxtrack-bridge/internal/logging"
	"foxtrack-bridge/lan"
	mqttpkg "foxtrack-bridge/mqtt"
	"foxtrack-bridge/update"
	"foxtrack-bridge/version"
	"foxtrack-bridge/webhook"
)

var (
	configStore *config.Config
	configMutex sync.RWMutex
	lanCtrl     = lan.NewController()
)

// logBuf stores recent log lines for display in the UI log panel.
var (
	logBuf   []string
	logBufMu sync.Mutex
	logSubs  []chan string
	logSubMu sync.Mutex
)

// logWriter captures log output, appends it to logBuf, and fans it out to SSE subscribers.
type logWriter struct{ underlying io.Writer }

func (lw *logWriter) Write(p []byte) (int, error) {
	line := strings.TrimRight(string(p), "\r\n")
	if line != "" {
		observeLogLine(line)
		logBufMu.Lock()
		logBuf = append(logBuf, line)
		if len(logBuf) > 500 {
			logBuf = logBuf[len(logBuf)-500:]
		}
		logBufMu.Unlock()

		logSubMu.Lock()
		for _, ch := range logSubs {
			select {
			case ch <- line:
			default:
			}
		}
		logSubMu.Unlock()
	}
	return lw.underlying.Write(p)
}

// sseEscape makes a string safe to embed in a single SSE data field.
func sseEscape(s string) string {
	return strings.NewReplacer("\n", " ", "\r", "").Replace(s)
}

// StartServer opens the port, then loads the config, connects the printers
// and serves the dashboard until the server stops. The port comes first: a
// Bridge that cannot open it (another copy is running) returns the error
// before it connects to any printer or starts any background loop.
// onListening, if set, runs once the dashboard is ready to answer.
func StartServer(port int, onListening func()) error {
	// "Only this computer" (listen_local_only) binds 127.0.0.1; the default is
	// every interface, which Docker and other devices on the network need.
	bindHost := ""
	if config.PeekListenLocalOnly() {
		bindHost = "127.0.0.1"
		log.Printf("The dashboard listens on this computer only (127.0.0.1), as set in Settings.")
	}
	ln, err := listenWithRetry(fmt.Sprintf("%s:%d", bindHost, port), listenWait)
	if err != nil {
		err = portError{port: port, err: err}
		reportStartupError(err.Error())
		return err
	}

	newConfig := false
	cfg, err := config.LoadConfig()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("No config found; starting fresh")
			newConfig = true
		} else if !errors.Is(err, config.ErrCorrupt) {
			// Unreadable, not unparseable (permissions, a directory in the
			// way): the file may be fine, so leave it alone and stop.
			return serveStartupError(ln, fmt.Sprintf("The config file could not be read (%v). The Bridge will not start with an empty config. Fix the file's permissions and start FoxTrack Bridge again.", err), onListening)
		} else {
			// The file exists but failed to load. Never start with an empty
			// config in that case, because a later save would overwrite the user's
			// printers. Move the bad file aside first.
			backup, backupErr := config.BackupCorrupt()
			if backupErr != nil {
				return serveStartupError(ln, fmt.Sprintf("The config file failed to load (%v) and could not be backed up (%v). The Bridge will not start with an empty config. Fix or move the file by hand and start FoxTrack Bridge again.", err, backupErr), onListening)
			}
			log.Printf("ERROR: config failed to load (%v); the original file was backed up to %s; starting with an empty config", err, backup)
			noteConfigReset(backup, time.Now())
		}
		cfg = &config.Config{Printers: []config.Printer{}}
		if newConfig {
			// A brand-new install gets the safe defaults. A config that already
			// exists keeps its old behaviour for every setting added later
			// (a missing key means what it always meant).
			cfg = newInstallConfig()
		}
	}
	clearStartupError()

	// Normally main already did this before the config loaded (setupLogging);
	// a caller that did not still gets the UI stream.
	installLogWriter()
	logging.SetConfigDebug(cfg.DebugLog)

	configMutex.Lock()
	configStore = cfg
	configMutex.Unlock()

	// Recorded so the assistant's get_bridge_info tool can report it.
	serverPort = port

	mqttpkg.OnCloudAuthFailed = func() {
		cloudSignInLog.seen() // the connection loop just logged the rejection
		expireCloudToken()
	}
	wirePlugs()
	startPlugRelay()
	connectPrinters(nil, cfg)

	// Units shipped before v2.3.1 used Restart=on-failure, so the clean exit an
	// update makes on purpose left the bridge stopped instead of coming back on
	// the new binary. Repair that here so no one has to edit systemd by hand.
	if msg, err := update.EnsureRestartAlways(); err != nil {
		log.Printf("[startup] could not make the service restart after an update: %v", err)
	} else if msg != "" {
		log.Printf("[startup] %s", msg)
	}

	update.SetChannelSource(func() string {
		configMutex.RLock()
		defer configMutex.RUnlock()
		if configStore == nil {
			return ""
		}
		return configStore.UpdateChannel
	})
	printJobs.loadSeen(config.ConfigDir())
	go autoUpdateLoop()
	go pollBridgeCommands()
	go backup.Loop()
	startOutbox()
	startEventWatcher()
	runStartupHooks()

	http.HandleFunc("/", handleRoot)
	http.HandleFunc("/logo.png", handleLogo)
	http.HandleFunc("/logo-192.png", pngHandler(logo192PNG))
	http.HandleFunc("/logo-light.png", pngHandler(logoLightPNG))
	http.HandleFunc("/logo-dark.png", pngHandler(logoDarkPNG))
	http.HandleFunc("/manifest.webmanifest", handleManifest)
	http.HandleFunc("/favicon.ico", handleFavicon)
	http.HandleFunc("/tailwind.css", cssHandler(tailwindCSS))
	http.HandleFunc("/icons.css", cssHandler(iconsCSS))
	http.HandleFunc("/fonts.css", cssHandler(fontsCSS))
	http.HandleFunc("/fonts/", fontHandler)
	http.HandleFunc("/api/config", handleConfig)
	http.HandleFunc("/api/printers", handlePrinters)
	http.HandleFunc("/api/printers/", handlePrinterByName) // PUT (edit), PATCH, DELETE /api/printers/{id}
	http.HandleFunc("/api/status", handleStatus)
	http.HandleFunc("/api/relay-health", handleRelayHealth)
	http.HandleFunc("/api/foxtrack/check", handleFoxTrackCheck) // GET: try the saved bridge token once
	http.HandleFunc("/api/version", handleVersion)
	http.HandleFunc("/api/update/check", handleUpdateCheck)
	http.HandleFunc("/api/update/install", handleUpdateInstall)
	http.HandleFunc("/api/update/restart", handleUpdateRestart)
	http.HandleFunc("/api/test", handleTest)
	http.HandleFunc("/api/control/", handleControl)                      // /api/control/{name}/{command}
	http.HandleFunc("/api/camera/", handleCamera)                        // /api/camera/{name}
	http.HandleFunc("/api/logs", handleLogs)                             // GET: SSE log stream
	http.HandleFunc("/api/logs/folder", handleLogFolder)                 // GET: where the log files are; POST: open that folder on this computer
	http.HandleFunc("/api/history", handleHistory)                       // GET all history records
	http.HandleFunc("/api/history/", handleHistoryByPrinter)             // GET /api/history/{name}
	http.HandleFunc("POST /api/history/note", handleHistoryNote)         // POST: set a note on one record
	http.HandleFunc("GET /api/history/samples", handleHistorySamples)    // GET: one record's temperature samples
	http.HandleFunc("POST /api/history/recover", handleHistoryRecover)   // POST: merge old history files back in
	http.HandleFunc("/api/cloud/", handleCloud)                          // Bambu Cloud account: status, login, verify, token, devices, unlink, retry
	http.HandleFunc("/api/ai/settings", handleAISettings)                // GET/POST: assistant provider settings
	http.HandleFunc("/api/ai/models", handleAIModels)                    // POST: list a provider's models
	http.HandleFunc("/api/ai/chat", handleAIChat)                        // POST: answer one message
	http.HandleFunc("/api/discover", handleDiscover)                     // GET: find printers on the local network
	http.HandleFunc("/api/network", handleNetwork)                       // GET: this computer's dashboard URLs
	http.HandleFunc("/api/plug/test", handlePlugTest)                    // POST: read a smart plug once
	http.HandleFunc("/api/virtual-printer", handleVirtualPrinter)        // GET: virtual printer address (key only as a flag)
	http.HandleFunc("/api/virtual-printer/key", handleVirtualPrinterKey) // POST: show the key

	// No WriteTimeout: the camera and event streams stay open. The header
	// timeout stops a client that opens a connection and never sends a request.
	srv := &http.Server{
		Handler:           guardWrites(requireAuth(http.DefaultServeMux)),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	printStartupBanner(port)
	if onListening != nil {
		onListening()
	}
	err = srv.Serve(ln)
	log.Printf("Server error: %v", err)
	return err
}

// connectPrinters opens the saved printers' connections at startup. A test
// swaps it to see that a Bridge without its port connects to nothing.
var connectPrinters = syncPrinterConnections

// preRestartTimeout bounds the hooks that run before an update restart
// (outbox flush, lock release): a stuck hook must not block the update.
const preRestartTimeout = 10 * time.Second

// listenWait is how long StartServer waits for a port that is still in use.
var listenWait = 8 * time.Second

// portError is a port the Bridge could not open, in words the user can act on.
type portError struct {
	port int
	err  error
}

func (e portError) Error() string {
	if addrInUse(e.err) {
		return fmt.Sprintf("Port %d is already in use. Close the other program and start FoxTrack Bridge again. To use a different port, see the README.", e.port)
	}
	return fmt.Sprintf("Could not open port %d (%v).", e.port, e.err)
}

func (e portError) Unwrap() error { return e.err }

// addrInUse reports whether err says the port is taken. Windows reports it as
// WSAEADDRINUSE (10048), which syscall.EADDRINUSE does not match there.
func addrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && errno == 10048
}

// printerNameFor lets the control, camera and history URLs take a printer ID
// in place of the name: it returns the name of the printer with that ID, or
// token itself when no printer has it. The drivers below are keyed by name.
func printerNameFor(token string) string {
	if p, ok := printerByID(token); ok && token != "" {
		return p.Name
	}
	return token
}

// listenWithRetry opens the port, waiting up to wait while it is still in
// use: after a self-update the new Bridge starts while the old one is on its
// way out and still holds the port for a moment.
func listenWithRetry(addr string, wait time.Duration) (net.Listener, error) {
	deadline := time.Now().Add(wait)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil || !addrInUse(err) || time.Now().After(deadline) {
			return ln, err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

var privateRanges = []net.IPNet{
	{IP: net.ParseIP("10.0.0.0"), Mask: net.CIDRMask(8, 32)},
	{IP: net.ParseIP("172.16.0.0"), Mask: net.CIDRMask(12, 32)},
	{IP: net.ParseIP("192.168.0.0"), Mask: net.CIDRMask(16, 32)},
}

func isPrivateIP(ip net.IP) bool {
	for _, r := range privateRanges {
		if r.Contains(ip) {
			return true
		}
	}
	return false
}

func printStartupBanner(port int) {
	line := fmt.Sprintf("Dashboard: http://localhost:%d", port)
	if urls := lanURLs(port); len(urls) > 0 {
		line += " (on your network: " + strings.Join(urls, ", ") + ")"
	}
	log.Print(line)
}

// handleLogs streams log lines to the browser as SSE (Server-Sent Events).
func handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method == "OPTIONS" {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Send existing buffered lines on connect.
	logBufMu.Lock()
	snapshot := make([]string, len(logBuf))
	copy(snapshot, logBuf)
	logBufMu.Unlock()
	for _, line := range snapshot {
		fmt.Fprintf(w, "data: %s\n\n", sseEscape(line))
	}
	flusher.Flush()

	// Subscribe to new lines.
	ch := make(chan string, 64)
	logSubMu.Lock()
	logSubs = append(logSubs, ch)
	logSubMu.Unlock()
	defer func() {
		logSubMu.Lock()
		for i, c := range logSubs {
			if c == ch {
				logSubs = append(logSubs[:i], logSubs[i+1:]...)
				break
			}
		}
		logSubMu.Unlock()
	}()

	for {
		select {
		case line := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", sseEscape(line))
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func mqttPrinter(p config.Printer, cfg *config.Config) mqttpkg.Printer {
	return mqttpkg.Printer{
		Name:            p.Name,
		IP:              p.IP,
		Serial:          p.Serial,
		LANCode:         p.LANCode,
		APIKey:          cfg.APIKey,
		FoxTrack2APIKey: cfg.FoxTrack2APIKey,
		Cloud:           p.IsCloud(),
	}
}

// jsonHeaders sets the response content type for JSON API endpoints. The
// dashboard is served same-origin, so no CORS headers are sent.
// writeErr is how every API handler reports an error: the status and a JSON
// body {"error": msg}, msg written for the person who will read it. The
// dashboard's apiFetch and other clients then need to parse one shape only.
func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	body := map[string]string{"error": msg}
	// The refusal's text is shown as is in the dashboard, so the API detail
	// (how to confirm on purpose) rides in a separate "hint" field. This covers
	// both POST /api/config and POST /api/config/import.
	if msg == errRefuseClearPrinters.Error() {
		body["hint"] = refuseClearPrintersHint
	}
	json.NewEncoder(w).Encode(body)
}

func jsonHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
}

// newInstallConfig is the config of a Bridge that never had one. New settings
// that need a safe default start here; a config that exists keeps its old
// behaviour for every setting added after it was written (a missing key means
// what it always meant).
func newInstallConfig() *config.Config {
	return &config.Config{
		Printers: []config.Printer{},
		// frame-ancestors 'self' from the first request.
		Security: &config.Security{Framing: &config.Framing{}},
	}
}

// foxtrackWebOrigins are the browser origins allowed to call this bridge's
// control and camera endpoints cross-origin.
//
// The FoxTrack web app tries the local bridge first for pause/resume/stop/light
// and falls back to the cloud command queue when that call fails. With no CORS
// headers the browser rejected every response, so the fast path always looked
// like it had failed (*after* the bridge had already executed the command),
// and the queued copy then ran it a second time a few seconds later.
//
// Deliberately an allow-list rather than "*": /api/control has no auth of its
// own, so a wildcard would let any page the user happens to visit read their
// printer state and drive their printers.
var foxtrackWebOrigins = map[string]bool{
	"https://foxtrack.studio":     true,
	"https://www.foxtrack.studio": true,
}

// foxtrackBetaOrigin is the FoxTrack beta site. Like a loopback dev server it is
// accepted only by a dev build or with FOXTRACK_BRIDGE_DEV_ORIGINS=1.
const foxtrackBetaOrigin = "https://foxtrack-beta.lovable.app"

// devOriginsAllowed says whether the beta site and loopback dev servers may call
// the bridge cross-origin. A release build refuses them: any web page the user
// opens that runs on localhost (a dev server, a local app) could otherwise
// drive their printers. A source build (version "dev") allows them, and so does
// FOXTRACK_BRIDGE_DEV_ORIGINS=1 for someone developing the web app.
func devOriginsAllowed() bool {
	return !version.IsValid(version.AppVersion) || os.Getenv("FOXTRACK_BRIDGE_DEV_ORIGINS") == "1"
}

func isFoxTrackWebOrigin(origin string) bool {
	if foxtrackWebOrigins[origin] {
		return true
	}
	if !devOriginsAllowed() {
		return false
	}
	if origin == foxtrackBetaOrigin {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")
}

// writeSaveFailed answers a change that took effect in memory but could not
// be written to the config file, so the dashboard doesn't show it as saved.
func writeSaveFailed(w http.ResponseWriter, err error) {
	log.Printf("ERROR: failed to save config: %v", err)
	writeErr(w, http.StatusInternalServerError, "The change is active, but the config file could not be written ("+err.Error()+"). It will be lost when the Bridge restarts.")
}

// writeSaveRefused answers a change that was not applied because the config
// file could not be written, so nothing changed in memory either.
func writeSaveRefused(w http.ResponseWriter, err error) {
	log.Printf("ERROR: failed to save config: %v", err)
	writeErr(w, http.StatusInternalServerError, "The settings could not be written to the config file, so nothing was changed ("+err.Error()+").")
}

// maxRequestBody caps every request body. Nothing the dashboard or FoxTrack
// sends comes close; the cap only stops a client from exhausting memory.
const maxRequestBody = 1 << 20

// guardWrites refuses state-changing requests a browser sends from another
// site. The API has no auth of its own, so without this any page the user
// visits could POST a text/plain body (no CORS preflight) to /api/config and
// swap the FoxTrack token or clear the printers. Browsers always send Origin
// on a cross-origin POST, PUT, PATCH or DELETE; scripts and curl send none and
// are let through, as before. The FoxTrack web app may reach the control and
// camera endpoints only (see foxtrackWebOrigins).
func guardWrites(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		}
		if !hostAllowed(r.Host) {
			writeHostRefused(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			// A scan floods the network, so another site may not start one
			// with an <img> tag.
			if r.URL.Path == "/api/discover" && !writeAllowed(r) {
				writeErr(w, http.StatusForbidden, "cross-site request refused")
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !writeAllowed(r) {
			writeErr(w, http.StatusForbidden, "cross-site request refused")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// writeAllowed decides for a state-changing request. Sec-Fetch-Site is the
// browser's own verdict and still holds behind a reverse proxy that rewrites
// Host; Origin against Host covers browsers that don't send it.
func writeAllowed(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	origin := r.Header.Get("Origin")
	switch {
	case site == "same-origin" || site == "none":
		return true
	case site == "" && origin == "":
		return true // not a browser
	case origin != "" && sameOrigin(origin, r.Host):
		return true
	}
	// The FoxTrack site may reach the camera route only. /api/control/ is
	// same-origin (the dashboard) or no-Origin (scripts): a browser on another
	// site picks the printer by name, which is not unique across Bridges.
	return isFoxTrackWebOrigin(origin) && strings.HasPrefix(r.URL.Path, "/api/camera/")
}

// crossOriginRequest reports a browser request from another site, judged the
// way writeAllowed judges a write (Sec-Fetch-Site, then Origin against Host).
func crossOriginRequest(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	origin := r.Header.Get("Origin")
	switch {
	case site == "same-origin" || site == "none":
		return false
	case origin == "":
		return false
	}
	return !sameOrigin(origin, r.Host)
}

// hostAllowed blocks DNS rebinding: a public site whose name was re-pointed
// at this computer sends its own name as Host, and the browser then treats
// the dashboard as that site (same-origin), so the write guard would pass.
// Allowed: IP addresses, localhost, a name with no dot, the LAN-only suffixes
// (.local, .lan, .home.arpa, .internal, .localhost), Tailscale MagicDNS names
// (.ts.net: only Tailscale serves that zone, and its records point at the
// tailnet's own devices, so a website cannot re-point one at this computer),
// this computer's name, and any name in FOXTRACK_BRIDGE_ALLOWED_HOSTS
// (comma-separated, for a reverse proxy on a real domain). Public names cannot
// end in the LAN suffixes.
func hostAllowed(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" || net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home.arpa", ".internal", ".localhost", ".ts.net"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	if name, err := os.Hostname(); err == nil && strings.EqualFold(host, name) {
		return true
	}
	for _, h := range strings.Split(os.Getenv("FOXTRACK_BRIDGE_ALLOWED_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" && strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// sameOrigin reports whether a browser Origin header names this server.
func sameOrigin(origin, host string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.EqualFold(u.Host, host)
}

// pathTail returns the request path after prefix, still percent-encoded, so a
// printer name holding "/" or "%" survives intact until the caller unescapes
// it once.
func pathTail(r *http.Request, prefix string) string {
	return strings.TrimPrefix(r.URL.EscapedPath(), prefix)
}

// allowWebOrigin echoes an allowed Origin back as CORS headers. Chrome's
// Private Network Access check additionally requires the private-network header
// before a public HTTPS page may reach a loopback or LAN address, so preflights
// for these endpoints fail without it.
func allowWebOrigin(w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	if origin == "" || !isFoxTrackWebOrigin(origin) {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	w.Header().Set("Access-Control-Allow-Private-Network", "true")
	w.Header().Set("Access-Control-Max-Age", "600")
}

func handleRoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(uiHTML)
}

func handleLogo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Write(logoPNG)
}

// handleManifest serves the web app manifest so the dashboard can be
// installed to a phone home screen.
func handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/manifest+json")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(manifestJSON)
}

// handleFavicon serves the main logo as the favicon.
func handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(logoPNG)
}

// pngHandler returns an http.HandlerFunc that serves the given bytes as a PNG.
// Used for the embedded theme-specific logos.
func pngHandler(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(body)
	}
}

// cssHandler returns an http.HandlerFunc that serves the given bytes as CSS.
// Used for the embedded, locally-served stylesheets so the dashboard has zero
// CDN dependencies.
func cssHandler(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Write(body)
	}
}

// fontHandler serves the embedded Inter woff2 files from web/fonts.
func fontHandler(w http.ResponseWriter, r *http.Request) {
	name := path.Base(r.URL.Path) // path.Base strips any traversal segments
	data, err := fontsFS.ReadFile("fonts/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(data)
}

// handleStatus reports live status keyed by printer ID. mqttpkg.GetPrintersState
// and lanCtrl.GetStates are both internally name-keyed (out of scope to change),
// so the merged result is translated through configStore.Printers before encoding.
func handleStatus(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	merged := mqttpkg.GetPrintersState()
	for k, v := range lanCtrl.GetStates() {
		merged[k] = v
	}

	configMutex.RLock()
	nameToID := make(map[string]string, len(configStore.Printers))
	for _, p := range configStore.Printers {
		if p.ID != "" {
			nameToID[p.Name] = p.ID
		}
	}
	configMutex.RUnlock()

	byID := make(map[string]*mqttpkg.TelemetryData, len(merged))
	var dropped []string
	for name, v := range merged {
		id, ok := nameToID[name]
		if !ok {
			dropped = append(dropped, name)
			continue
		}
		// The plug has its own poller: read it now, so a printer the plug
		// switched off (no reports, so no plug on its last one) still shows the
		// plug and its Plug on button.
		c := *v
		c.Plug = mqttpkg.PlugState(name)
		// A quiet printer whose plug is off has no power: show it offline,
		// not the last state it reported (a Bambu account printer keeps that
		// state, since the account connection stays up).
		if pl := c.Plug; pl != nil && pl.Reachable && !pl.On &&
			!(telemetryReporting(v) && time.Now().Unix()-v.Timestamp < int64(plugRelayQuiet/time.Second)) {
			c = mqttpkg.TelemetryData{Status: "disconnected", PrinterID: v.PrinterID, Timestamp: v.Timestamp, Plug: pl}
		}
		byID[id] = &c
	}
	if len(dropped) > 0 {
		log.Printf("[status] dropped live status for %d printer(s) with no matching config entry: %v", len(dropped), dropped)
	}
	json.NewEncoder(w).Encode(byID)
}

// handleRelayHealth reports a FoxTrack rejection the user has to act on: a
// revoked or mistyped bridge token, or a workspace whose plan no longer covers
// the Bridge. Those answers never change on a retry, so they used to be tried
// three times and dropped, and the dashboard looked healthy while nothing at all
// reached FoxTrack. Returns {"problem": null} when the relay is fine.
func handleRelayHealth(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "GET" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	json.NewEncoder(w).Encode(map[string]any{
		"problem":   webhook.RelayHealth(),
		"delivered": webhook.RelayDelivered(), // a report was accepted since start
	})
}

// handleFoxTrackCheck tries the saved bridge token once against FoxTrack, so
// Settings can say "Connected" or why not right after a save, before any
// printer has reported. It calls checkFoxTrackLink (bridge-commands?check=1),
// which takes no command, and the answer updates the dashboard's FoxTrack
// warning the same way the poll's does. Always 200 {"state", "message"}.
func handleFoxTrackCheck(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != "GET" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	configMutex.RLock()
	key := ""
	if configStore != nil {
		key = configStore.FoxTrack2APIKey
	}
	configMutex.RUnlock()
	state, msg := "not_set", ""
	if key != "" {
		err := checkFoxTrackLink(key)
		state, msg = foxtrackCheckState(err)
		if err != nil {
			log.Printf("[foxtrack] token check: %v", err)
		}
	}
	json.NewEncoder(w).Encode(map[string]string{"state": state, "message": msg})
}

// foxtrackCheckState turns the result of a bridge-commands GET into a state
// and the plain-English line Settings shows.
func foxtrackCheckState(err error) (state, message string) {
	var statusErr *httpStatusError
	var netErr net.Error
	switch {
	case err == nil:
		return "ok", ""
	case errors.As(err, &statusErr) && statusErr.code == http.StatusUnauthorized:
		return "bad_token", "FoxTrack did not accept this token. Copy it again from FoxTrack (Settings > Integrations > FoxTrack Bridge), paste it here and save."
	case errors.As(err, &statusErr) && statusErr.code == http.StatusForbidden:
		return "plan", "This FoxTrack workspace's plan does not include the Bridge. It needs the Pro or Farm plan."
	case errors.As(err, &netErr):
		return "offline", "The Bridge cannot reach FoxTrack. Check this computer's internet connection."
	default:
		return "error", "FoxTrack is not answering right now. The Bridge will keep trying."
	}
}

func handleVersion(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "GET" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"version": version.AppVersion})
}

func handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "GET" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()

	result, err := update.CheckLatest(ctx)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(result)
}

func handleUpdateInstall(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "POST" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	if err := update.StartInstall(ctx); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "update staged, restart when ready"})
}

func handleUpdateRestart(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "POST" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	lifecycle.RunPreRestart(preRestartTimeout)
	if err := update.RestartToApply(); err != nil {
		lifecycle.RunRestartAborted()
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "message": "restarting to apply update"})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}

	go func() {
		time.Sleep(700 * time.Millisecond)
		os.Exit(0)
	}()
}

// handleControl handles printer control commands.
// URL: /api/control/{printerName}/{command}
// Commands: pause, resume, stop, start (optionally with a file_name), light_on
// and light_off, the smart plug commands, and whatever else the printer's
// driver accepts (runControl routes each one).
func handleControl(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	// No CORS headers here: another site (FoxTrack's page included) may not
	// control a printer by name. FoxTrack falls back to its command queue.
	if crossOriginRequest(r) {
		writeErr(w, http.StatusForbidden, "cross-origin control refused")
		return
	}
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "POST" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Parse /api/control/{name}/{command}
	parts := strings.Split(pathTail(r, "/api/control/"), "/")
	if len(parts) != 2 {
		writeErr(w, http.StatusBadRequest, "usage: /api/control/{printer_name}/{command}")
		return
	}
	printerName, err := url.PathUnescape(parts[0])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid printer name")
		return
	}
	printerName = printerNameFor(printerName)
	command := parts[1]

	var args map[string]interface{}
	if r.Body != nil {
		defer r.Body.Close()
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&args); err != nil && err != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON body"})
			return
		}
	}

	if err := refuseHomeMidPrint(printerName, command); err != nil {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	idem := controlKey(printerName, command, r.Header.Get("Idempotency-Key"))
	if !reserveControlKey(idem, time.Now()) {
		// The same click again (a retry of one that worked, or a second request
		// while the first is still running): it runs once.
		json.NewEncoder(w).Encode(map[string]string{"status": "ok", "command": command, "printer": printerName})
		return
	}
	if err := runControl(printerName, command, args); err != nil {
		releaseControlKey(idem) // a failed command may be retried
		code := http.StatusBadRequest
		if errors.Is(err, errControlBlocked) {
			code = http.StatusConflict
		}
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "command": command, "printer": printerName})
}

// runControl sends one control command to a printer of any kind: its plug,
// the Bambu MQTT session, or the LAN driver. /api/control and the Home
// Assistant MQTT export both go through it.
func runControl(printerName, command string, args map[string]interface{}) error {
	// A start with a file name takes the complete file-start path (upload
	// check, remote print for the printer's kind), not the driver's bare start.
	if command == "start" {
		if file, _ := args["file_name"].(string); strings.TrimSpace(file) != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			return startStoredFile(ctx, printerName, file)
		}
	}
	switch {
	case isPlugCommand(command):
		return runPlugCommand(printerName, command)
	case printerIsBambu(printerName):
		// A printer that refuses control (no Developer Mode) is not sent
		// more commands it will refuse; the error says how to fix it. Pause
		// and stop always go out: a stale refusal must never block them.
		if mqttpkg.ControlBlocked(printerName) && command != "stop" && command != "pause" {
			return errControlBlocked
		}
		return mqttpkg.SendCommandWithArgs(printerName, command, args)
	}
	return lanCtrl.SendCommand(printerName, command, args)
}

var errControlBlocked = errors.New(mqttpkg.ControlBlockedMsg)

// Idempotency keys the dashboard sends with each click, remembered for 10
// minutes, so a retried request runs its command once.
var (
	controlKeysMu sync.Mutex
	controlKeys   = map[string]time.Time{}
)

// controlKey is what a key is remembered under: the same key sent for
// another printer or command is a different request. Empty without a key.
func controlKey(printer, command, key string) string {
	if key == "" || len(key) > 100 {
		return ""
	}
	return printer + "\x00" + command + "\x00" + key
}

// reserveControlKey claims key for a command about to run. It reports false
// when the key was already claimed in the last 10 minutes: that request is a
// repeat and must not run again. Claiming before the command runs, under one
// lock, is what stops two in-flight requests with the same key from both
// running. An empty key is never a repeat.
func reserveControlKey(key string, now time.Time) bool {
	if key == "" {
		return true
	}
	controlKeysMu.Lock()
	defer controlKeysMu.Unlock()
	if t, ok := controlKeys[key]; ok && now.Sub(t) < 10*time.Minute {
		return false
	}
	if len(controlKeys) > 500 {
		for k, t := range controlKeys {
			if now.Sub(t) >= 10*time.Minute {
				delete(controlKeys, k)
			}
		}
	}
	controlKeys[key] = now
	return true
}

// releaseControlKey gives a claim back when its command failed, so the
// dashboard's retry with the same key runs.
func releaseControlKey(key string) {
	if key == "" {
		return
	}
	controlKeysMu.Lock()
	defer controlKeysMu.Unlock()
	delete(controlKeys, key)
}

// handleCamera proxies the BambuLab MJPEG camera stream.
// URL: /api/camera/{printerName}
// BambuLab streams MJPEG on port 6000 with basic auth (bblp:lancode).
func handleCamera(w http.ResponseWriter, r *http.Request) {
	allowWebOrigin(w, r)
	if r.Method == "OPTIONS" {
		return
	}

	printerName := pathTail(r, "/api/camera/")
	printerName = strings.TrimSuffix(printerName, "/")
	if decodedName, err := url.PathUnescape(printerName); err == nil {
		printerName = decodedName
	}
	printerName = printerNameFor(printerName)

	// Find the printer config. Copy it by value while holding the lock: the
	// delete handler compacts configStore.Printers in place, so a pointer into
	// the slice would race once the lock is released.
	configMutex.RLock()
	var found config.Printer
	ok := false
	for i := range configStore.Printers {
		if configStore.Printers[i].Name == printerName {
			found = configStore.Printers[i]
			ok = true
			break
		}
	}
	configMutex.RUnlock()

	if !ok {
		writeErr(w, http.StatusNotFound, "That printer is no longer in the Bridge. Reload the page.")
		return
	}

	if !isBambuPrinterConfig(found) {
		if err := lanCtrl.ProxyCamera(w, r, found.Name); err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	ip := found.IP
	if found.IsCloud() && ip == "" {
		ip = mqttpkg.CloudIP(found.Serial)
	}
	if found.IsCloud() && ip == "" {
		writeErr(w, http.StatusServiceUnavailable, "The camera needs the printer's IP address. Wait a minute for the printer to report it, or enter it with the pencil icon.")
		return
	}
	if found.IsCloud() && found.LANCode == "" {
		writeErr(w, http.StatusServiceUnavailable, "The camera needs the printer's access code. Enter the access code from the printer screen with the pencil icon.")
		return
	}
	if useRTSP(found) {
		rtspCameraStream(w, r, found, ip)
		return
	}
	bambuCameraStream(w, r, ip, found.LANCode, printerName)
}

// bambuCameraStream proxies a BambuLab printer camera using the proprietary binary
// protocol on port 6000.
//
// Auth: 80-byte binary struct (NOT JSON):
//
//	[0:4]  = 0x40 (LE u32), magic
//	[4:8]  = 0x3000 (LE u32), command
//	[8:16] = 8 zero bytes, padding
//	[16:48] = "bblp" NUL-padded to 32 bytes, username
//	[48:80] = access_code NUL-padded to 32 bytes, password
//
// Each frame: 16-byte header where bytes [0:4] are the LE u32 JPEG payload size,
// followed by that many bytes of JPEG data.
//
// Only the A1 and P1 series serve this protocol. The X1 and H2 series stream
// RTSP on port 322 instead: handleCamera sends those models to rtspCameraStream
// (camera_rtsp.go) before this function is reached.
func bambuCameraStream(w http.ResponseWriter, r *http.Request, ip, lanCode, printerName string) {
	proxyBambuCamera(w, r, net.JoinHostPort(ip, "6000"), lanCode, printerName)
}

// bambuFirstFrameTimeout bounds the wait for the first picture. A printer can
// accept the connection and then send nothing (wrong access code, a model that
// does not serve this stream), and without a limit the dashboard spins forever.
// bambuFrameStallTimeout ends a stream that stops sending frames. Both are
// variables so tests can shorten them.
var (
	bambuFirstFrameTimeout = 15 * time.Second
	bambuFrameStallTimeout = 30 * time.Second
)

const bambuCameraNoFrames = "The printer accepted the camera connection but sent no picture. Check the LAN access code on the printer screen and enter it again with the pencil icon."

// bambuCameraNoAnswer is shown when a Bambu Lab printer's camera cannot be
// reached at all (a missing ffmpeg has its own message, rtspNeedsFFmpeg).
const bambuCameraNoAnswer = "The camera did not answer. Turn on Liveview on the printer."

// cameraWriteTimeout is how long one picture may take to reach the viewer. A
// phone that went to sleep stops reading without closing the connection, and
// without a limit the write blocks forever, holding the printer's one camera
// session (or an ffmpeg). A variable so tests can shorten it.
var cameraWriteTimeout = 10 * time.Second

// writeMJPEGFrame sends one picture of a multipart stream, each write limited
// by cameraWriteTimeout. A ResponseWriter that cannot set a deadline (a test
// recorder) is written without one.
func writeMJPEGFrame(w http.ResponseWriter, rc *http.ResponseController, boundary string, frame []byte) error {
	_ = rc.SetWriteDeadline(time.Now().Add(cameraWriteTimeout))
	if _, err := fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", boundary, len(frame)); err != nil {
		return err
	}
	if _, err := w.Write(frame); err != nil {
		return err
	}
	if _, err := fmt.Fprint(w, "\r\n"); err != nil {
		return err
	}
	return rc.Flush()
}

func proxyBambuCamera(w http.ResponseWriter, r *http.Request, addr, lanCode, printerName string) {
	stream, err := capture.DialBambu(addr, lanCode)
	if err != nil {
		log.Printf("[camera/%s] %v", printerName, err)
		writeErr(w, http.StatusBadGateway, bambuCameraNoAnswer)
		return
	}
	defer stream.Close()
	// Reads block on the printer: closing the connection is how a viewer that
	// left ends the wait.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-r.Context().Done():
			stream.Close()
		case <-done:
		}
	}()

	// Wait for the first picture before answering, so a printer that sends
	// nothing produces an error the dashboard can show instead of a spinner.
	stream.SetReadDeadline(time.Now().Add(bambuFirstFrameTimeout))
	frame, err := stream.Next()
	if err != nil {
		log.Printf("[camera/%s] no picture from the printer: %v", printerName, err)
		writeErr(w, http.StatusBadGateway, bambuCameraNoFrames)
		return
	}

	// Start MJPEG response
	const boundary = "bambu"
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+boundary)
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)

	for {
		if err := writeMJPEGFrame(w, rc, boundary, frame); err != nil {
			return // client disconnected or stopped reading
		}
		stream.SetReadDeadline(time.Now().Add(bambuFrameStallTimeout))
		if frame, err = stream.Next(); err != nil {
			if r.Context().Err() == nil {
				log.Printf("[camera/%s] %v", printerName, err)
			}
			return
		}
	}
}

// redactedPrinter mirrors config.Printer for API responses, with the secret
// fields (LAN access code, Moonraker API key) blanked and replaced by
// "is set" flags so the UI can show that a value exists without seeing it.
type redactedPrinter struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	IP           string `json:"ip,omitempty"`
	Serial       string `json:"serial,omitempty"`
	LANCode      string `json:"lan_code"`
	LANCodeSet   bool   `json:"lan_code_set"`
	MoonrakerURL string `json:"moonraker_url,omitempty"`
	APIKey       string `json:"api_key"`
	APIKeySet    bool   `json:"api_key_set"`
	WebcamURL    string `json:"webcam_url,omitempty"`
	CameraHidden bool   `json:"camera_hidden"`
	Connection   string `json:"connection,omitempty"`

	PrusaLinkURL          string `json:"prusalink_url,omitempty"`
	HomeAssistantURL      string `json:"home_assistant_url,omitempty"`
	HomeAssistantTokenSet bool   `json:"home_assistant_token_set,omitempty"`
	HAStateEntity         string `json:"ha_state_entity,omitempty"`
	HAProgressEntity      string `json:"ha_progress_entity,omitempty"`
	HANozzleEntity        string `json:"ha_nozzle_entity,omitempty"`
	HABedEntity           string `json:"ha_bed_entity,omitempty"`
	HAFileEntity          string `json:"ha_file_entity,omitempty"`
	HARemainingEntity     string `json:"ha_remaining_entity,omitempty"`
	OctoPrintURL          string `json:"octoprint_url,omitempty"`
	// Plug comes as stored, minus its secrets (local key, password, token).
	Plug          *config.Plug `json:"plug,omitempty"`
	PlugSecretSet bool         `json:"plug_secret_set,omitempty"`

	// A user:pass@ login typed into an address is a secret. The addresses above
	// are shown without it, and these say it is still stored. Saving an address
	// unchanged keeps the login (resolveConfigUpdate).
	MoonrakerLoginSet     bool `json:"moonraker_url_login_set,omitempty"`
	WebcamLoginSet        bool `json:"webcam_url_login_set,omitempty"`
	PrusaLinkLoginSet     bool `json:"prusalink_url_login_set,omitempty"`
	HomeAssistantLoginSet bool `json:"home_assistant_url_login_set,omitempty"`
	OctoPrintLoginSet     bool `json:"octoprint_url_login_set,omitempty"`
}

// redactedConfig mirrors config.Config with the FoxTrack cloud tokens blanked
// the same way. Secrets never leave the server.
type redactedConfig struct {
	APIKey             string            `json:"api_key"`
	APIKeySet          bool              `json:"api_key_set"`
	FoxTrack2APIKey    string            `json:"foxtrack2_api_key"`
	FoxTrack2APIKeySet bool              `json:"foxtrack2_api_key_set"`
	Printers           []redactedPrinter `json:"printers"`
	AutoUpdate         bool              `json:"auto_update,omitempty"`
	ListenLocalOnly    bool              `json:"listen_local_only"`
	BambuCloud         *redactedCloud    `json:"bambu_cloud,omitempty"`
	AI                 *redactedAI       `json:"ai,omitempty"`
	// VirtualPrinter is shown without its key; POST /api/virtual-printer/key
	// returns it for the Show key button.
	VirtualPrinter *redactedVirtualPrinter `json:"virtual_printer,omitempty"`
	// SettingsNotSaved is true while the last save failed because the settings
	// file or its folder is read-only (see settingsNotSaved). It is a live flag,
	// never stored in config.json.
	SettingsNotSaved bool `json:"settings_not_saved,omitempty"`
	// ConfigRecovered is set when config.json was damaged and a backup was
	// restored at startup (backups_routes.go). Never stored.
	ConfigRecovered *configRecoveredInfo `json:"config_recovered,omitempty"`
	// ConfigReset is set when config.json was damaged and nothing could be
	// restored, so the Bridge started with no printers. Never stored.
	ConfigReset *configResetInfo `json:"config_reset,omitempty"`
}

type redactedVirtualPrinter struct {
	Enabled   bool `json:"enabled,omitempty"`
	Port      int  `json:"port,omitempty"`
	APIKeySet bool `json:"api_key_set"`
}

// redactedAI mirrors config.AI without the provider key, the same way
// redactedCloud drops the Bambu access token. APIKeySet is what lets the
// dashboard show "a key is saved" without ever holding one.
type redactedAI struct {
	Enabled       bool   `json:"enabled"`
	Preset        string `json:"preset,omitempty"`
	BaseURL       string `json:"base_url,omitempty"`
	Model         string `json:"model,omitempty"`
	APIKeySet     bool   `json:"api_key_set"`
	AllowCamera   bool   `json:"allow_camera"`
	WatchFailures bool   `json:"watch_failures"`
	WatchEveryMin int    `json:"watch_every_min,omitempty"`
	Configured    bool   `json:"configured"`
}

// redactAI converts the stored AI settings into the view the dashboard gets.
func redactAI(a *config.AI) *redactedAI {
	if a == nil {
		return nil
	}
	return &redactedAI{
		Enabled:       a.Enabled,
		Preset:        a.Preset,
		BaseURL:       a.BaseURL,
		Model:         a.Model,
		APIKeySet:     a.APIKey != "",
		AllowCamera:   a.AllowCamera,
		WatchFailures: a.WatchFailures,
		WatchEveryMin: a.WatchEveryMin,
		Configured:    a.Configured(),
	}
}

// redactedCloud mirrors config.BambuCloud without the access token.
type redactedCloud struct {
	Linked         bool   `json:"linked"`
	Email          string `json:"email,omitempty"`
	Region         string `json:"region,omitempty"`
	TokenExpiresAt int64  `json:"token_expires_at,omitempty"`
}

func redactPrinter(p config.Printer) redactedPrinter {
	var plug *config.Plug
	if p.Plug != nil {
		cp := *p.Plug
		cp.LocalKey, cp.Password, cp.Token = "", "", ""
		plug = &cp
	}
	return redactedPrinter{
		ID:           p.ID,
		Name:         p.Name,
		IP:           p.IP,
		Serial:       p.Serial,
		LANCodeSet:   p.LANCode != "",
		MoonrakerURL: stripURLLogin(p.MoonrakerURL),
		APIKeySet:    p.APIKey != "",
		WebcamURL:    stripURLLogin(p.WebcamURL),
		CameraHidden: p.CameraHidden,
		Connection:   p.Connection,

		PrusaLinkURL:          stripURLLogin(p.PrusaLinkURL),
		HomeAssistantURL:      stripURLLogin(p.HomeAssistantURL),
		HomeAssistantTokenSet: p.HomeAssistantToken != "",
		HAStateEntity:         p.HAStateEntity,
		HAProgressEntity:      p.HAProgressEntity,
		HANozzleEntity:        p.HANozzleEntity,
		HABedEntity:           p.HABedEntity,
		HAFileEntity:          p.HAFileEntity,
		HARemainingEntity:     p.HARemainingEntity,
		OctoPrintURL:          stripURLLogin(p.OctoPrintURL),
		Plug:                  plug,
		PlugSecretSet:         plugHasSecret(p.Plug),

		MoonrakerLoginSet:     hasURLLogin(p.MoonrakerURL),
		WebcamLoginSet:        hasURLLogin(p.WebcamURL),
		PrusaLinkLoginSet:     hasURLLogin(p.PrusaLinkURL),
		HomeAssistantLoginSet: hasURLLogin(p.HomeAssistantURL),
		OctoPrintLoginSet:     hasURLLogin(p.OctoPrintURL),
	}
}

// assignMissingIDs fills in a fresh, server-generated ID for any printer that
// doesn't already have one. Printers that already carry an ID (backfilled at
// boot, or echoed back by a client that already knows it) are left untouched:
// an ID is generated once on creation and never changed.
func assignMissingIDs(printers []config.Printer) {
	for i := range printers {
		if printers[i].ID == "" {
			printers[i].ID = config.NewPrinterID()
		}
	}
}

// normalizeName folds a printer name for uniqueness comparisons only. Every
// identity lookup by name elsewhere in this file (delete, camera, control,
// applyStoredSecrets' name-fallback) stays exact-match and untouched;
// case-folding applies solely to the uniqueness guards below.
func normalizeName(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// errDuplicatePrinterName marks a save rejected because it would introduce
// two printers sharing the same name (case-insensitively). Matched via
// errors.Is in handleConfig to pick the right HTTP status.
var errDuplicatePrinterName = errors.New("printer names must be unique")

// hasDuplicateName reports whether incoming's name collides
// (case-insensitively) with any printer already in existing.
func hasDuplicateName(existing []config.Printer, incoming config.Printer) bool {
	target := normalizeName(incoming.Name)
	for _, p := range existing {
		if normalizeName(p.Name) == target {
			return true
		}
	}
	return false
}

// samePrinterIdentity reports whether a and b are the same machine: Bambu Lab
// (LAN or cloud) by serial number; Klipper, PrusaLink and OctoPrint by kind
// and address. Home Assistant printers often share one server, so they match
// only when the address and every entity are the same.
func samePrinterIdentity(a, b config.Printer) bool {
	if a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case config.KindBambu:
		serial := strings.TrimSpace(a.Serial)
		return serial != "" && strings.EqualFold(serial, strings.TrimSpace(b.Serial))
	case config.KindHomeAssistant:
		same := func(x, y string) bool { return strings.TrimSpace(x) == strings.TrimSpace(y) }
		return identityEndpoint(a) == identityEndpoint(b) &&
			same(a.HAStateEntity, b.HAStateEntity) && same(a.HAProgressEntity, b.HAProgressEntity) &&
			same(a.HANozzleEntity, b.HANozzleEntity) && same(a.HABedEntity, b.HABedEntity) &&
			same(a.HAFileEntity, b.HAFileEntity) && same(a.HARemainingEntity, b.HARemainingEntity)
	}
	e := identityEndpoint(a)
	return e != "" && e == identityEndpoint(b)
}

// identityEndpoint is printerEndpoint with an address typed without a scheme
// read as http://, so "10.0.0.5:7125" and "http://10.0.0.5:7125" match.
func identityEndpoint(p config.Printer) string {
	e := printerEndpoint(p)
	if p.Kind() != config.KindBambu && e != "" && !strings.Contains(e, "://") {
		e = "http://" + e
	}
	return e
}

// alreadyAdded returns the printer in existing that is the same machine as p.
func alreadyAdded(existing []config.Printer, p config.Printer) (config.Printer, bool) {
	for _, o := range existing {
		if samePrinterIdentity(o, p) {
			return o, true
		}
	}
	return config.Printer{}, false
}

// duplicatePrinterError refuses a printer that is already saved under another
// entry. It counts as errDuplicatePrinterName, so it answers 409.
type duplicatePrinterError struct{ name string }

func (e duplicatePrinterError) Error() string        { return "Already added as \"" + e.name + "\"." }
func (e duplicatePrinterError) Is(target error) bool { return target == errDuplicatePrinterName }

// previousNameOwner returns the printer that used name before a rename. Print
// history is filed under current AND previous names, so a printer that takes
// someone else's old name would show that printer's prints as its own.
func previousNameOwner(printers []config.Printer, name string) (string, bool) {
	target := normalizeName(name)
	for _, p := range printers {
		for _, prev := range p.PreviousNames {
			if normalizeName(prev) == target {
				return p.Name, true
			}
		}
	}
	return "", false
}

// rejectDuplicateNames refuses a printer list in which two printers share a
// name (case-insensitively). No list is let through with a duplicate: control,
// history and live state are keyed by name, and a stored config that had one
// is repaired when it loads (config.LoadConfig renames the later printer), so
// a strict check here cannot lock a user out of saving.
func rejectDuplicateNames(printers []config.Printer) error {
	seen := make(map[string]bool, len(printers))
	for _, p := range printers {
		norm := normalizeName(p.Name)
		if norm != "" && seen[norm] {
			return fmt.Errorf("more than one printer named %q: %w", p.Name, errDuplicatePrinterName)
		}
		seen[norm] = true
	}
	return nil
}

// errBlankPrinterName marks a save rejected because it would add a printer with
// no name. A nameless printer is not just cosmetic: control, camera, history and
// the MQTT/Moonraker drivers are all keyed by name, so a blank one both fails
// every lookup and blocks the next printer from using a blank-ish name.
// Matched via errors.Is in handleConfig to pick the right HTTP status.
var errBlankPrinterName = errors.New("every printer must have a name")

// maxPrinterNameRunes is FoxTrack's limit for the printer name header; a
// longer name would be refused by every report, so it is refused here first.
const maxPrinterNameRunes = 128

var errPrinterNameTooLong = errors.New("Printer names are limited to 128 characters")

// rejectLongNames refuses a printer list with a name FoxTrack would not accept.
func rejectLongNames(printers []config.Printer) error {
	for _, p := range printers {
		if utf8.RuneCountInString(strings.TrimSpace(p.Name)) > maxPrinterNameRunes {
			return errPrinterNameTooLong
		}
	}
	return nil
}

// rejectNewlyBlankNames checks a full-replace printer list against the previous
// one and rejects only a nameless entry that the payload itself introduces. A
// blank name already on disk is grandfathered through for the same reason a
// pre-existing duplicate is (as duplicates once were): no
// name check existed before, and a strict reject would leave such an install
// permanently unable to save any change, including the rename that would fix it.
func rejectNewlyBlankNames(oldPrinters, newPrinters []config.Printer) error {
	countBlank := func(printers []config.Printer) int {
		n := 0
		for _, p := range printers {
			if strings.TrimSpace(p.Name) == "" {
				n++
			}
		}
		return n
	}
	if countBlank(newPrinters) > countBlank(oldPrinters) {
		return errBlankPrinterName
	}
	return nil
}

func redactConfig(cfg *config.Config) redactedConfig {
	out := redactedConfig{
		APIKeySet:          cfg.APIKey != "",
		FoxTrack2APIKeySet: cfg.FoxTrack2APIKey != "",
		Printers:           make([]redactedPrinter, len(cfg.Printers)),
		AutoUpdate:         cfg.AutoUpdate,
		ListenLocalOnly:    cfg.ListenLocalOnly,
	}
	for i, p := range cfg.Printers {
		out.Printers[i] = redactPrinter(p)
	}
	if bc := cfg.BambuCloud; bc.Linked() {
		out.BambuCloud = &redactedCloud{Linked: true, Email: bc.Email, Region: bc.Region, TokenExpiresAt: bc.ExpiresAt}
	}
	out.AI = redactAI(cfg.AI)
	if v := cfg.VirtualPrinter; v != nil {
		out.VirtualPrinter = &redactedVirtualPrinter{Enabled: v.Enabled, Port: v.Port, APIKeySet: v.APIKey != ""}
	}
	out.SettingsNotSaved = settingsNotSaved.Load()
	return out
}

// applyStoredSecrets fills empty secret fields on an incoming config from the
// currently stored one. The dashboard posts back the redacted config it
// received, so an empty secret means "keep the existing value", and only a
// non-empty value replaces a stored secret. Printers are matched by ID
// first (the stable identity that survives a rename), falling back to name
// only for the degenerate case of an incoming printer with no ID at all (a
// legacy or hand-crafted payload that predates this field). The caller must
// hold configMutex.
func applyStoredSecrets(newCfg, old *config.Config) {
	if old == nil {
		return
	}
	if newCfg.APIKey == "" {
		newCfg.APIKey = old.APIKey
	}
	if newCfg.FoxTrack2APIKey == "" {
		newCfg.FoxTrack2APIKey = old.FoxTrack2APIKey
	}
	// The dashboard never sends the Bambu account (it only ever sees a
	// redacted view), so an absent or token-less block means "keep it".
	if newCfg.BambuCloud == nil || newCfg.BambuCloud.AccessToken == "" {
		newCfg.BambuCloud = old.BambuCloud
	}
	// Same rule for the assistant settings, and for the same reason: they are
	// only ever written through /api/ai/settings, and /api/config only ever
	// shows a redacted view of them. An absent block from this path means
	// "keep it", so a Settings save can never wipe the provider key.
	if newCfg.AI == nil {
		newCfg.AI = old.AI
	} else if newCfg.AI.APIKey == "" && old.AI != nil && old.AI.APIKey != "" {
		// A kept key only survives while it still goes to the same provider
		// (the same rule /api/ai/settings applies).
		if sameAIProvider(newCfg.AI, old.AI) {
			newCfg.AI.APIKey = old.AI.APIKey
		} else {
			log.Printf("[assistant] provider endpoint changed with no new key; the saved API key was not carried over")
		}
	}
	oldByID := make(map[string]config.Printer, len(old.Printers))
	oldByName := make(map[string]config.Printer, len(old.Printers))
	for _, p := range old.Printers {
		if p.ID != "" {
			oldByID[p.ID] = p
		}
		oldByName[p.Name] = p
	}
	for i := range newCfg.Printers {
		p := &newCfg.Printers[i]
		p.Plug = normalizePlug(p.Plug)
		prev, ok := config.Printer{}, false
		if p.ID != "" {
			prev, ok = oldByID[p.ID]
		} else {
			// Only an ID-less payload may match by name: a new printer that
			// reuses an old name must not inherit the old printer's secrets.
			// The match adopts the stored ID, so FoxTrack keeps knowing it.
			prev, ok = oldByName[p.Name]
			if ok {
				p.ID = prev.ID
			}
		}
		if !ok {
			continue
		}
		keepPrinterSecrets(p, prev)
		keepPlugSecrets(p.Plug, prev.Plug)
		// PreviousNames has no redacted-view counterpart, so a client echoing
		// back the config it was given always omits it. Treat "absent" as "keep"
		// rather than letting a round-trip drop the rename history.
		if len(p.PreviousNames) == 0 && len(prev.PreviousNames) > 0 {
			p.PreviousNames = append([]string(nil), prev.PreviousNames...)
		}
	}
}

// keepPrinterSecrets fills p's blank secrets from prev, but only where the
// secret would still go to the machine it was saved for: a printer repointed
// at another address must not carry the old machine's key or token along
// (and a stale key would only produce confusing auth failures). The LAN code
// belongs to the physical printer, so it follows the serial, not the IP.
func keepPrinterSecrets(p *config.Printer, prev config.Printer) {
	dropped := false
	if p.LANCode == "" && prev.LANCode != "" {
		if strings.EqualFold(strings.TrimSpace(p.Serial), strings.TrimSpace(prev.Serial)) {
			p.LANCode = prev.LANCode
		} else {
			dropped = true
		}
	}
	if p.APIKey == "" && prev.APIKey != "" {
		if sameHost(p.MoonrakerURL, prev.MoonrakerURL) && sameHost(p.PrusaLinkURL, prev.PrusaLinkURL) && sameHost(p.OctoPrintURL, prev.OctoPrintURL) {
			p.APIKey = prev.APIKey
		} else {
			dropped = true
		}
	}
	if p.HomeAssistantToken == "" && prev.HomeAssistantToken != "" {
		if sameHost(p.HomeAssistantURL, prev.HomeAssistantURL) {
			p.HomeAssistantToken = prev.HomeAssistantToken
		} else {
			dropped = true
		}
	}
	if dropped {
		log.Printf("[config] %s: address changed with no new key; the saved key was not carried over", p.Name)
	}
}

// sameHost reports whether two addresses name the same machine (scheme and
// host, port included; the path may differ). Unparseable values compare as
// trimmed text.
func sameHost(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == b {
		return true
	}
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// sameAIProvider reports whether two assistant settings point at the same
// provider endpoint, so a kept key never goes to a server it was not saved for.
func sameAIProvider(a, b *config.AI) bool {
	if a == nil || b == nil {
		return false
	}
	trim := func(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }
	return a.Preset == b.Preset && trim(a.BaseURL) == trim(b.BaseURL)
}

// errRefuseClearPrinters is returned when a POST /api/config body would replace a
// non-empty printer list with an empty one and does not carry
// "confirm_clear_printers": true. Its message is sent as the 409 response body, so
// it is written to be understandable by an end user surfacing it in any client
// (the dashboard shows it as is during a restore). A client that means it sends
// "confirm_clear_printers": true in the body, or ?confirm_clear_printers=true
// on /api/config/import.
var errRefuseClearPrinters = errors.New("This would remove every saved printer, so it was blocked. Your printers were kept.")

// refuseClearPrintersHint is sent next to errRefuseClearPrinters as "hint" in
// the 409 body, for API clients that mean to remove every printer.
const refuseClearPrintersHint = `To remove every printer on purpose, send "confirm_clear_printers": true in the body of POST /api/config, or ?confirm_clear_printers=true on POST /api/config/import.`

// resolveConfigUpdate applies a POST /api/config request body to the previous
// config, enforcing the printer-preservation invariants:
//   - if the body omits the "printers" key entirely, existing printers are kept
//     untouched (partial update, used by Settings saves);
//   - if the body carries "printers": [] while printers currently exist, the
//     update is refused unless it also carries "confirm_clear_printers": true;
//   - otherwise the printer list is replaced as given.
//
// Blank top-level/per-printer secrets are re-filled from old. old is not mutated.
func resolveConfigUpdate(old *config.Config, body []byte) (*config.Config, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	var incoming config.Config
	if err := json.Unmarshal(body, &incoming); err != nil {
		return nil, err
	}
	var meta struct {
		ConfirmClearPrinters bool `json:"confirm_clear_printers"`
		// ClearFoxTrackToken unlinks FoxTrack: a blank token otherwise means
		// "keep the stored one", so the dashboard needs an explicit way to
		// remove it.
		ClearFoxTrackToken bool `json:"clear_foxtrack_token"`
	}
	_ = json.Unmarshal(body, &meta) // best-effort; defaults to false

	_, printersPresent := raw["printers"]
	_, virtualPresent := raw["virtual_printer"]
	newCfg := incoming
	mergeVirtualPrinter(&newCfg, old, virtualPresent)
	// Every top-level setting is partial: a body that omits a key leaves the
	// stored value alone. Blank secrets are handled by applyStoredSecrets below;
	// auto_update is a bool, so "absent" is the only way to say "leave it", and
	// without this, a Settings save made from a dashboard whose /api/config load
	// failed would silently turn auto-update off.
	if _, ok := raw["auto_update"]; !ok && old != nil {
		newCfg.AutoUpdate = old.AutoUpdate
	}
	// update_channel is a string with no dashboard control yet, so a save from
	// a dashboard that omits it must keep the stored channel.
	if _, ok := raw["update_channel"]; !ok && old != nil {
		newCfg.UpdateChannel = old.UpdateChannel
	}
	if _, ok := raw["listen_local_only"]; !ok && old != nil {
		newCfg.ListenLocalOnly = old.ListenLocalOnly
	}
	if _, ok := raw["debug_log"]; !ok && old != nil {
		newCfg.DebugLog = old.DebugLog
	}
	switch {
	case !printersPresent:
		// Partial update: never touch printers. A deep copy, so old is never
		// aliased: applyStoredSecrets normalizes each printer's Plug, and a
		// shared Plug would be rewritten under readers holding old.
		if old != nil {
			newCfg.Printers = old.Clone().Printers
		}
	case len(newCfg.Printers) == 0 && old != nil && len(old.Printers) > 0 && !meta.ConfirmClearPrinters:
		return nil, errRefuseClearPrinters
	default:
		// Full replace. Entries that carry an ID (a rename/edit of an existing
		// printer) keep it untouched: the client must be able to echo back the
		// ID it has. Entries without one are matched by name in
		// applyStoredSecrets and get a fresh ID below only when nothing matched.
		if old != nil {
			if err := rejectDuplicateNames(newCfg.Printers); err != nil {
				return nil, err
			}
			if err := rejectNewlyBlankNames(old.Printers, newCfg.Printers); err != nil {
				return nil, err
			}
		}
		if err := rejectLongNames(newCfg.Printers); err != nil {
			return nil, err
		}
	}
	if old != nil {
		keepPrinterURLLogins(&newCfg, old) // the dashboard sees addresses without their login
	}
	applyStoredSecrets(&newCfg, old)
	if printersPresent {
		assignMissingIDs(newCfg.Printers) // genuinely new printers get their ID now
	}
	if meta.ClearFoxTrackToken {
		newCfg.APIKey, newCfg.FoxTrack2APIKey = "", ""
	}
	config.KeepFeatureBlocks(&newCfg, old)
	// Keys this build does not know (written by a newer one) stay as they were.
	config.CarryUnknown(&newCfg, old)
	return &newCfg, nil
}

func handleConfig(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	switch r.Method {
	case "OPTIONS":
		return
	case "GET":
		configMutex.RLock()
		defer configMutex.RUnlock()
		out := redactConfig(configStore)
		out.ConfigRecovered = recoveredInfo()
		out.ConfigReset = configResetState()
		json.NewEncoder(w).Encode(out)
	case "POST":
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		ch, err := changeConfig(func(old *config.Config) (*config.Config, error) {
			return resolveConfigUpdate(old, body)
		})
		if err != nil {
			if errors.Is(err, errRefuseClearPrinters) || errors.Is(err, errDuplicatePrinterName) {
				writeErr(w, http.StatusConflict, err.Error())
			} else {
				writeErr(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		oldCfg, snapshot, saveErr := ch.Old, ch.Saved, ch.SaveErr
		logging.SetConfigDebug(snapshot.DebugLog)
		syncPrinterConnections(oldCfg, snapshot)
		if oldCfg == nil || oldCfg.FoxTrack2APIKey != snapshot.FoxTrack2APIKey {
			// A new or removed token: the old token's refusals no longer apply.
			webhook.ResetRelayHealth()
			wakeBridgeCommands()
		}
		if oldCfg != nil {
			// Tell the retry queues about a change of either token: a removed or
			// replaced token's queued retries must stop, a re-pasted one resumes.
			if oldCfg.APIKey != "" && oldCfg.APIKey != snapshot.APIKey {
				webhook.ForgetToken(oldCfg.APIKey)
			}
			if snapshot.APIKey != "" {
				webhook.UseToken(snapshot.APIKey)
			}
			if oldCfg.FoxTrack2APIKey != "" && oldCfg.FoxTrack2APIKey != snapshot.FoxTrack2APIKey {
				webhook.ForgetToken(oldCfg.FoxTrack2APIKey)
			}
			if snapshot.FoxTrack2APIKey != "" {
				webhook.UseToken(snapshot.FoxTrack2APIKey)
			}
		}
		// On purpose: the change stays active and the user is told it was not
		// written (a read-only config.json must not block every setting).
		if saveErr != nil {
			writeSaveFailed(w, saveErr)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func handlePrinters(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	switch r.Method {
	case "OPTIONS":
		return
	case "GET":
		configMutex.RLock()
		printers := make([]redactedPrinter, len(configStore.Printers))
		for i, p := range configStore.Printers {
			printers[i] = redactPrinter(p)
		}
		configMutex.RUnlock()
		json.NewEncoder(w).Encode(printers)
	case "POST":
		var p config.Printer
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		normalizePrinterAddresses(&p) // stored as a full URL, or a bare Bambu IP
		if p.IsCloud() {
			// Network lookup (cached, paced) happens before the lock is taken.
			ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
			err := resolveCloudPrinter(ctx, &p)
			cancel()
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
		} else {
			p.Connection = "" // LAN is the zero value; never store an unknown mode
		}

		// Trim on create only: an existing printer's name is its lookup key and
		// is never rewritten behind the user's back.
		p.Name = strings.TrimSpace(p.Name)
		p.Plug = normalizePlug(p.Plug)
		if p.Name == "" {
			writeErr(w, http.StatusBadRequest, errBlankPrinterName.Error())
			return
		}
		if err := rejectLongNames([]config.Printer{p}); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		ch, err := editConfig(func(next *config.Config) error {
			// The same machine saved twice would open two connections to it.
			if dup, ok := alreadyAdded(next.Printers, p); ok {
				return &configRefusal{http.StatusConflict, duplicatePrinterError{name: dup.Name}.Error()}
			}
			if hasDuplicateName(next.Printers, p) {
				return &configRefusal{http.StatusConflict, fmt.Sprintf("You already have a printer named %q. Choose a different name.", p.Name)}
			}
			if owner, ok := previousNameOwner(next.Printers, p.Name); ok {
				return &configRefusal{http.StatusConflict, fmt.Sprintf("%q is an old name of printer %q, and its print history is filed under that name; choose another name", p.Name, owner)}
			}
			// Server-generated only: a client-supplied id is never trusted on
			// create, so "generated once on creation" is an actual guarantee.
			p.ID = config.NewPrinterID()
			// next is a copy with its own printer list: an append cannot write
			// into the array the stored config shares with readers.
			next.Printers = append(next.Printers, p)
			return nil
		})
		var refusal *configRefusal
		if errors.As(err, &refusal) {
			writeErr(w, refusal.status, refusal.msg)
			return
		}
		cfg, saveErr := ch.Saved, ch.SaveErr
		if p.IsCloud() {
			syncCloud(cfg)
		} else if isBambuPrinterConfig(p) {
			mqttpkg.ConnectPrinter(mqttPrinter(p, cfg))
		} else {
			lanCtrl.AddOrUpdatePrinter(p, cfg.APIKey, cfg.FoxTrack2APIKey)
			log.Printf("[%s] connected via %s", p.Name, p.Kind())
		}
		plugs.Sync(cfg.Printers)
		if saveErr != nil {
			writeSaveFailed(w, saveErr)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "printer": redactPrinter(p)})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// handlePrinterByName handles DELETE /api/printers/{token}. token is checked
// against printer IDs first, falling back to an exact name match if it
// matches no ID, so the current, name-only dashboard keeps working exactly
// as before, while a future ID-aware client can delete by ID with no further
// server change. Deletion internals (mqtt/lan teardown) are still
// name-keyed, so once a match is resolved we always operate on the matched
// printer's actual Name, never the raw token.
func handlePrinterByName(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method == "PUT" {
		handleEditPrinter(w, r, strings.TrimPrefix(r.URL.Path, "/api/printers/"))
		return
	}
	if r.Method == "PATCH" {
		type patchBody struct {
			CameraHidden *bool `json:"camera_hidden"`
		}
		var pb patchBody
		if err := json.NewDecoder(r.Body).Decode(&pb); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json")
			return
		}
		if pb.CameraHidden == nil {
			writeErr(w, http.StatusBadRequest, "camera_hidden is required")
			return
		}
		token := strings.TrimPrefix(r.URL.Path, "/api/printers/")
		if token == "" {
			writeErr(w, http.StatusBadRequest, "missing printer id or name")
			return
		}
		var snapshot config.Printer
		ch, err := editConfig(func(next *config.Config) error {
			matchByID := false
			for _, p := range next.Printers {
				if p.ID != "" && p.ID == token {
					matchByID = true
					break
				}
			}
			var matched *config.Printer
			for i := range next.Printers {
				matches := next.Printers[i].Name == token
				if matchByID {
					matches = next.Printers[i].ID == token
				}
				if matches {
					matched = &next.Printers[i]
					break
				}
			}
			if matched == nil {
				return &configRefusal{http.StatusNotFound, "printer not found"}
			}
			matched.CameraHidden = *pb.CameraHidden
			snapshot = *matched
			return nil
		})
		var refusal *configRefusal
		if errors.As(err, &refusal) {
			writeErr(w, refusal.status, refusal.msg)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if ch.SaveErr != nil {
			writeSaveFailed(w, ch.SaveErr)
			return
		}
		json.NewEncoder(w).Encode(redactPrinter(snapshot))
		return
	}
	if r.Method != "DELETE" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, "/api/printers/")
	if token == "" {
		writeErr(w, http.StatusBadRequest, "missing printer id or name")
		return
	}

	var removedNames []string
	removedIDs := map[string]bool{}
	ch, err := editConfig(func(next *config.Config) error {
		matchByID := false
		for _, p := range next.Printers {
			if p.ID != "" && p.ID == token {
				matchByID = true
				break
			}
		}
		if !matchByID {
			// A name two printers share does not say which one to delete.
			sameName := 0
			for _, p := range next.Printers {
				if p.Name == token {
					sameName++
				}
			}
			if sameName > 1 {
				return &configRefusal{http.StatusConflict, "Two printers have this name. Rename one of them first."}
			}
		}
		printers := make([]config.Printer, 0, len(next.Printers))
		for _, p := range next.Printers {
			matches := p.Name == token
			if matchByID {
				matches = p.ID == token
			}
			if matches {
				removedNames = append(removedNames, p.Name)
				if p.ID != "" {
					removedIDs[p.ID] = true
				}
				continue
			}
			printers = append(printers, p)
		}
		if len(removedNames) == 0 {
			// Nothing matched: leave the stored config exactly as it was and say
			// so, rather than reporting a delete that never happened.
			return &configRefusal{http.StatusNotFound, "printer not found"}
		}
		// A copy of config.json as it is now, so a delete made by mistake can be
		// undone. A failed copy is logged and never stops the delete.
		if path, err := backup.SnapshotConfig(config.ConfigDir(), "delete", time.Now()); err != nil {
			log.Printf("[config] config.json copy before deleting a printer (%q) did not complete cleanly: %v", path, err)
		} else if path != "" {
			log.Printf("[config] config.json copied to %s before deleting %s", path, strings.Join(removedNames, ", "))
		}
		next.Printers = printers
		forgetPrinterIDs(next, removedIDs)
		return nil
	})
	var refusal *configRefusal
	if errors.As(err, &refusal) {
		writeErr(w, refusal.status, refusal.msg)
		return
	}
	cfg, saveErr := ch.Saved, ch.SaveErr
	if saveErr == nil {
		queueForget(removedIDs) // a delete that was not saved comes back on restart, with its queue
	}
	// Stop whichever connection type each removed printer had. Both calls
	// are no-ops for names they don't manage, so no need to know which type
	// it was.
	// syncCloud goes first: a cloud message arriving after RemovePrinterState
	// but before the unsubscribe would recreate the removed printer's state.
	if len(removedNames) > 0 {
		syncCloud(cfg) // unsubscribes a removed cloud printer without reconnecting
	}
	for _, name := range removedNames {
		mqttpkg.DisconnectPrinter(name)
		mqttpkg.RemovePrinterState(name)
		lanCtrl.RemovePrinter(name)
	}
	plugs.Sync(cfg.Printers)
	if saveErr != nil {
		writeSaveFailed(w, saveErr)
		return
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// printerEdit is the body of PUT /api/printers/{id}. A field that is left out
// keeps its stored value. A blank lan_code or api_key also keeps the stored
// secret, because the dashboard never receives secrets and cannot echo them.
type printerEdit struct {
	Name         *string `json:"name"`
	IP           *string `json:"ip"`
	Serial       *string `json:"serial"`
	LANCode      *string `json:"lan_code"`
	MoonrakerURL *string `json:"moonraker_url"`
	APIKey       *string `json:"api_key"`
	WebcamURL    *string `json:"webcam_url"`

	PrusaLinkURL       *string `json:"prusalink_url"`
	OctoPrintURL       *string `json:"octoprint_url"`
	HomeAssistantURL   *string `json:"home_assistant_url"`
	HomeAssistantToken *string `json:"home_assistant_token"`
	// Plug replaces the printer's plug when present; {"kind": ""} removes it.
	Plug              *config.Plug `json:"plug"`
	HAStateEntity     *string      `json:"ha_state_entity"`
	HAProgressEntity  *string      `json:"ha_progress_entity"`
	HANozzleEntity    *string      `json:"ha_nozzle_entity"`
	HABedEntity       *string      `json:"ha_bed_entity"`
	HAFileEntity      *string      `json:"ha_file_entity"`
	HARemainingEntity *string      `json:"ha_remaining_entity"`
}

var errPrinterNotFound = errors.New("printer not found")

// errRenameWhilePrinting blocks a rename during a print. A running print is
// tracked under the printer's name, so renaming mid-print would lose the
// print's history record.
var errRenameWhilePrinting = errors.New("finish or stop the current print before renaming this printer")

// errInvalidPrinterEdit marks an edit that leaves a required field blank.
var errInvalidPrinterEdit = errors.New("printer details are incomplete")

// applyPrinterEdit returns a copy of old with one printer edited, and that
// printer's index. token is matched against printer IDs first, then names, as
// DELETE does. busy reports whether a printer name has a print running. The
// printer keeps its ID and its type (Bambu LAN, Bambu cloud or Klipper): only
// the fields that type uses are applied. old is not mutated.
func applyPrinterEdit(old *config.Config, token string, edit printerEdit, busy func(name string) bool) (*config.Config, int, error) {
	cfg := old.Clone()
	idx := -1
	for i, p := range cfg.Printers {
		if p.ID != "" && p.ID == token {
			idx = i
			break
		}
	}
	if idx < 0 {
		for i, p := range cfg.Printers {
			if p.Name == token {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		return nil, -1, errPrinterNotFound
	}
	p := &cfg.Printers[idx]

	required := func(field *string, label string) (string, error) {
		v := strings.TrimSpace(*field)
		if v == "" {
			return "", fmt.Errorf("%w: the %s is required", errInvalidPrinterEdit, label)
		}
		return v, nil
	}

	if edit.Name != nil {
		name := strings.TrimSpace(*edit.Name)
		if name == "" {
			return nil, -1, errBlankPrinterName
		}
		if utf8.RuneCountInString(name) > maxPrinterNameRunes {
			return nil, -1, errPrinterNameTooLong
		}
		if name != p.Name {
			others := make([]config.Printer, 0, len(cfg.Printers))
			others = append(others, cfg.Printers[:idx]...)
			others = append(others, cfg.Printers[idx+1:]...)
			if hasDuplicateName(others, config.Printer{Name: name}) {
				return nil, -1, fmt.Errorf("a printer named %q already exists: %w", name, errDuplicatePrinterName)
			}
			if owner, ok := previousNameOwner(others, name); ok {
				return nil, -1, fmt.Errorf("%q is an old name of printer %q, and its print history is filed under that name: %w", name, owner, errDuplicatePrinterName)
			}
			if busy != nil && busy(p.Name) {
				return nil, -1, errRenameWhilePrinting
			}
			p.PreviousNames = addPreviousName(p.PreviousNames, p.Name, name)
			p.Name = name
		}
	}
	if edit.Plug != nil {
		g := *edit.Plug
		prevPlug := p.Plug
		p.Plug = normalizePlug(&g)
		keepPlugSecrets(p.Plug, prevPlug)
	}

	switch {
	case p.IsCloud():
		// The Bambu account supplies the serial and the access code. Only the
		// camera address belongs to the user, and it may be cleared.
		if edit.IP != nil {
			p.IP = bareHost(*edit.IP)
		}
	case isBambuPrinterConfig(*p):
		if edit.IP != nil {
			ip := bareHost(*edit.IP)
			v, err := required(&ip, "IP address")
			if err != nil {
				return nil, -1, err
			}
			p.IP = v
		}
		if edit.Serial != nil {
			v, err := required(edit.Serial, "serial number")
			if err != nil {
				return nil, -1, err
			}
			p.Serial = v
		}
		if edit.LANCode != nil && strings.TrimSpace(*edit.LANCode) != "" {
			p.LANCode = strings.TrimSpace(*edit.LANCode)
		}
	case p.Kind() == config.KindPrusaLink:
		if edit.PrusaLinkURL != nil {
			v, err := required(edit.PrusaLinkURL, "PrusaLink URL")
			if err != nil {
				return nil, -1, err
			}
			p.PrusaLinkURL = editedURL(v, p.PrusaLinkURL)
		}
		if edit.APIKey != nil && strings.TrimSpace(*edit.APIKey) != "" {
			p.APIKey = strings.TrimSpace(*edit.APIKey)
		}
		if edit.WebcamURL != nil {
			p.WebcamURL = strings.TrimSpace(*edit.WebcamURL)
		}
	case p.Kind() == config.KindOctoPrint:
		if edit.OctoPrintURL != nil {
			v, err := required(edit.OctoPrintURL, "OctoPrint URL")
			if err != nil {
				return nil, -1, err
			}
			p.OctoPrintURL = editedURL(v, p.OctoPrintURL)
		}
		if edit.APIKey != nil && strings.TrimSpace(*edit.APIKey) != "" {
			p.APIKey = strings.TrimSpace(*edit.APIKey)
		}
		if edit.WebcamURL != nil {
			p.WebcamURL = strings.TrimSpace(*edit.WebcamURL)
		}
	case p.Kind() == config.KindHomeAssistant:
		for _, f := range []struct {
			in, out *string
			label   string
		}{
			{edit.HomeAssistantURL, &p.HomeAssistantURL, "Home Assistant URL"},
			{edit.HAStateEntity, &p.HAStateEntity, "state entity"},
		} {
			if f.in != nil {
				v, err := required(f.in, f.label)
				if err != nil {
					return nil, -1, err
				}
				if f.out == &p.HomeAssistantURL {
					v = editedURL(v, p.HomeAssistantURL)
				}
				*f.out = v
			}
		}
		if edit.HomeAssistantToken != nil && strings.TrimSpace(*edit.HomeAssistantToken) != "" {
			p.HomeAssistantToken = strings.TrimSpace(*edit.HomeAssistantToken)
		}
		for _, f := range []struct{ in, out *string }{
			{edit.HAProgressEntity, &p.HAProgressEntity},
			{edit.HANozzleEntity, &p.HANozzleEntity},
			{edit.HABedEntity, &p.HABedEntity},
			{edit.HAFileEntity, &p.HAFileEntity},
			{edit.HARemainingEntity, &p.HARemainingEntity},
			{edit.WebcamURL, &p.WebcamURL},
		} {
			if f.in != nil {
				*f.out = strings.TrimSpace(*f.in)
			}
		}
	default:
		if edit.MoonrakerURL != nil {
			v, err := required(edit.MoonrakerURL, "Moonraker URL")
			if err != nil {
				return nil, -1, err
			}
			p.MoonrakerURL = editedURL(v, p.MoonrakerURL)
		}
		if edit.APIKey != nil && strings.TrimSpace(*edit.APIKey) != "" {
			p.APIKey = strings.TrimSpace(*edit.APIKey)
		}
		if edit.WebcamURL != nil {
			p.WebcamURL = strings.TrimSpace(*edit.WebcamURL)
		}
	}
	// An edit that points this printer at another saved printer's machine
	// would open a second connection to it. An edit that keeps the serial or
	// address passes, even where an older config already holds such a pair.
	if !samePrinterIdentity(old.Printers[idx], *p) {
		for i, o := range cfg.Printers {
			if i != idx && samePrinterIdentity(o, *p) {
				return nil, -1, duplicatePrinterError{name: o.Name}
			}
		}
	}
	// A secret that was not typed again is kept only while it still goes to
	// the same machine (keepPrinterSecrets): repointing a printer at a new
	// address with a blank key must not send the old key there.
	blank := func(s *string) bool { return s == nil || strings.TrimSpace(*s) == "" }
	if blank(edit.LANCode) {
		p.LANCode = ""
	}
	if blank(edit.APIKey) {
		p.APIKey = ""
	}
	if blank(edit.HomeAssistantToken) {
		p.HomeAssistantToken = ""
	}
	prev := old.Printers[idx]
	// Both sides are compared with their addresses normalised: a printer saved
	// by an older version can hold "10.0.0.5:7125", which the dashboard now
	// sends back as "http://10.0.0.5:7125", and the same machine must keep its
	// key. Only the kept secrets are copied back; p's addresses stay as edited.
	cmp := withAddressesNormalized(*p)
	keepPrinterSecrets(&cmp, withAddressesNormalized(prev))
	p.LANCode, p.APIKey, p.HomeAssistantToken = cmp.LANCode, cmp.APIKey, cmp.HomeAssistantToken
	// keepPrinterSecrets drops a secret whose machine changed. Where a blank
	// secret leaves the printer unusable, refuse the edit instead of saving it
	// (Klipper's key is optional, so it is not checked).
	if isBambuPrinterConfig(prev) && !prev.IsCloud() && strings.TrimSpace(p.Serial) != "" && strings.TrimSpace(p.LANCode) == "" {
		return nil, -1, invalidPrinterEdit("Enter the access code again when you change the serial number.")
	}
	switch prev.Kind() {
	case config.KindPrusaLink, config.KindOctoPrint:
		if prev.APIKey != "" && p.APIKey == "" {
			return nil, -1, invalidPrinterEdit(enterKeyAgain)
		}
	case config.KindHomeAssistant:
		if prev.HomeAssistantToken != "" && p.HomeAssistantToken == "" {
			return nil, -1, invalidPrinterEdit(enterKeyAgain)
		}
	}
	return cfg, idx, nil
}

// enterKeyAgain is shown when an edit moves a printer to a new address and the
// saved key or token (which belongs to the old address) was not typed again.
const enterKeyAgain = "Enter the key or token again when you change the address."

// invalidPrinterEdit is an errInvalidPrinterEdit whose text is msg alone, so
// the dashboard shows the sentence as written.
func invalidPrinterEdit(msg string) error { return printerEditError(msg) }

type printerEditError string

func (e printerEditError) Error() string        { return string(e) }
func (e printerEditError) Is(target error) bool { return target == errInvalidPrinterEdit }

// addPreviousName records oldName in a printer's rename history. A name the
// printer takes back is dropped from the history, so it never lists its own
// current name.
func addPreviousName(names []string, oldName, newName string) []string {
	out := make([]string, 0, len(names)+1)
	for _, n := range names {
		if n != newName && n != oldName {
			out = append(out, n)
		}
	}
	if strings.TrimSpace(oldName) != "" {
		out = append(out, oldName)
	}
	return out
}

// printingPrinterNames returns the names of printers with a print running or
// paused. Both state maps take their own locks, so call it without configMutex.
func printingPrinterNames() map[string]bool {
	states := mqttpkg.GetPrintersState()
	for k, v := range lanCtrl.GetStates() {
		states[k] = v
	}
	busy := make(map[string]bool)
	for name, t := range states {
		if t != nil && (t.Status == "printing" || t.Status == "paused") {
			busy[name] = true
		}
	}
	return busy
}

// handleEditPrinter handles PUT /api/printers/{token}. It changes a saved
// printer's name and connection details (a new IP address after a router
// change, a corrected serial, a new access code) without removing and adding
// the printer again.
func handleEditPrinter(w http.ResponseWriter, r *http.Request, token string) {
	var edit printerEdit
	if err := json.NewDecoder(r.Body).Decode(&edit); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid json"})
		return
	}
	busy := printingPrinterNames()

	var idx int
	ch, err := changeConfig(func(old *config.Config) (*config.Config, error) {
		var next *config.Config
		var err error
		next, idx, err = applyPrinterEdit(old, token, edit, func(name string) bool { return busy[name] })
		return next, err
	})
	if err != nil {
		status := http.StatusBadRequest
		switch {
		case errors.Is(err, errPrinterNotFound):
			status = http.StatusNotFound
		case errors.Is(err, errDuplicatePrinterName), errors.Is(err, errRenameWhilePrinting):
			status = http.StatusConflict
		}
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	before := ch.Old.Printers[idx]
	snapshot := ch.Saved
	after := snapshot.Printers[idx]
	saveErr := ch.SaveErr
	reconnectEditedPrinter(before, after, snapshot)
	plugs.Sync(snapshot.Printers)
	if saveErr != nil {
		writeSaveFailed(w, saveErr)
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "printer": redactPrinter(after)})
}

// reconnectEditedPrinter restarts one edited printer's connection when its name
// or a connection field changed, and leaves every other printer alone. A rename
// is a remove under the old name followed by an add under the new one, because
// the MQTT and Moonraker drivers are keyed by name.
func reconnectEditedPrinter(before, after config.Printer, cfg *config.Config) {
	renamed := before.Name != after.Name
	switch {
	case after.IsCloud():
		if renamed {
			mqttpkg.RenameSession(before.Name, after.Name)
		}
		// syncCloud before the removal: it carries the live state over to the
		// new name and unsubscribes the old one.
		if renamed || before.IP != after.IP {
			syncCloud(cfg)
		}
		if renamed {
			mqttpkg.RemovePrinterState(before.Name)
		}
	case isBambuPrinterConfig(before) || isBambuPrinterConfig(after):
		// A printer that stops being a usable Bambu LAN printer (its access
		// code went blank) still has a session under its old name to close.
		bambuNow := isBambuPrinterConfig(after)
		if bambuNow && isBambuPrinterConfig(before) && !renamed && mqttPrinter(before, cfg) == mqttPrinter(after, cfg) {
			return
		}
		log.Printf("[%s] printer edited; restarting MQTT connection", after.Name)
		mqttpkg.DisconnectPrinter(before.Name)
		if renamed {
			mqttpkg.RenameSession(before.Name, after.Name)
			mqttpkg.RemovePrinterState(before.Name)
		}
		if bambuNow {
			mqttpkg.ConnectPrinter(mqttPrinter(after, cfg))
		}
	default:
		if !renamed && httpConnFields(before) == httpConnFields(after) {
			return
		}
		if renamed {
			lanCtrl.RenamePrinter(before.Name, after.Name) // a print in progress keeps its session
			lanCtrl.RemovePrinter(before.Name)
		}
		lanCtrl.AddOrUpdatePrinter(after, cfg.APIKey, cfg.FoxTrack2APIKey)
		log.Printf("[%s] printer edited; reconnected via %s", after.Name, after.Kind())
	}
}

// httpConnFields lists what an HTTP printer's poll loop reads from its config,
// so an edit that changes none of them leaves the loop running.
func httpConnFields(p config.Printer) [13]string {
	return [...]string{p.MoonrakerURL, p.APIKey, p.WebcamURL, p.PrusaLinkURL,
		p.HomeAssistantURL, p.HomeAssistantToken, p.HAStateEntity, p.HAProgressEntity,
		p.HANozzleEntity, p.HABedEntity, p.HAFileEntity, p.HARemainingEntity, p.OctoPrintURL}
}

// printerHistory returns the local print history for the printer named name,
// including prints recorded under the names it had before a rename.
func printerHistory(name string) ([]history.Record, error) {
	names := map[string]bool{name: true}
	if p, ok := findPrinter(name); ok {
		for _, n := range p.PreviousNames {
			names[n] = true
		}
	}
	if len(names) == 1 {
		return history.ForPrinter(name)
	}
	all, err := history.Load()
	if err != nil {
		return nil, err
	}
	out := []history.Record{}
	for _, rec := range all {
		if names[rec.PrinterName] {
			out = append(out, rec)
		}
	}
	return out, nil
}

// syncPrinterConnections reconciles running printer connections with cfg.
// oldCfg is the previously active config (nil at startup): Bambu printers whose
// connection-relevant fields (IP, serial, LAN code, webhook keys) changed are
// restarted, removed ones are disconnected and their state cleaned up, and
// unchanged ones are left untouched so their telemetry never blips.
func syncPrinterConnections(oldCfg, cfg *config.Config) {
	oldBambu := map[string]mqttpkg.Printer{}
	if oldCfg != nil {
		for _, p := range oldCfg.Printers {
			if isBambuPrinterConfig(p) && !p.IsCloud() {
				oldBambu[p.Name] = mqttPrinter(p, oldCfg)
			}
		}
	}

	for _, p := range cfg.Printers {
		if !isBambuPrinterConfig(p) || p.IsCloud() {
			continue // cloud printers share one account connection (syncCloud below)
		}
		newP := mqttPrinter(p, cfg)
		if old, ok := oldBambu[p.Name]; ok {
			delete(oldBambu, p.Name)
			if old == newP {
				continue // unchanged: leave the running connection alone
			}
			log.Printf("[%s] connection settings changed; restarting MQTT connection", p.Name)
			mqttpkg.DisconnectPrinter(p.Name)
		}
		mqttpkg.ConnectPrinter(newP)
	}

	// Bambu printers no longer in cfg (deleted, or switched to Klipper):
	// stop their goroutines and drop all per-printer state.
	for name := range oldBambu {
		mqttpkg.DisconnectPrinter(name)
		mqttpkg.RemovePrinterState(name)
	}

	lanCtrl.SyncPrinters(cfg.Printers, cfg.APIKey, cfg.FoxTrack2APIKey)
	syncCloud(cfg)
	// Cloud printers no longer in cfg: syncCloud has unsubscribed them, so
	// their state can go without a late report bringing it back.
	if oldCfg != nil {
		stillBambu := map[string]bool{}
		for _, p := range cfg.Printers {
			if isBambuPrinterConfig(p) {
				stillBambu[p.Name] = true
			}
		}
		for _, p := range oldCfg.Printers {
			if isBambuPrinterConfig(p) && p.IsCloud() && !stillBambu[p.Name] {
				mqttpkg.RemovePrinterState(p.Name)
			}
		}
	}
	plugs.Sync(cfg.Printers)
	syncVirtualPrinter(cfg)
}

func printerIsBambu(name string) bool {
	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore == nil {
		return false
	}
	for _, p := range configStore.Printers {
		if p.Name == name {
			return isBambuPrinterConfig(p)
		}
	}
	return false
}

// handleHistory returns one page of the print history, newest first, without
// temperature samples: GET /api/history?offset=&limit=&printer=
// The reply is {records, total, offset, limit, pending[, costs, currency]}.
func handleHistory(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "GET" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	offset, limit, printer := historyPageParams(r)
	records, total, err := history.Page(offset, limit, printer)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	// costs[i] prices records[i] with the Costs settings; currency is what
	// the user typed. Both are empty until prices are set.
	out := map[string]interface{}{
		"records": records, "total": total, "offset": offset, "limit": limit,
		"pending": history.PendingCount(),
	}
	configMutex.RLock()
	if c := configStore.Costs; c != nil {
		bs := make([]costs.Breakdown, len(records))
		for i, rec := range records {
			bs[i] = costs.ForRecord(c, rec)
		}
		out["costs"], out["currency"] = bs, c.Currency
	}
	configMutex.RUnlock()
	json.NewEncoder(w).Encode(out)
}

// handleHistoryByPrinter returns print history for a single printer.
// URL: /api/history/{printerName}
func handleHistoryByPrinter(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method == "OPTIONS" {
		return
	}
	if r.Method != "GET" {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	name := pathTail(r, "/api/history/")
	name = strings.TrimSuffix(name, "/")
	if decoded, err := url.PathUnescape(name); err == nil {
		name = decoded
	}
	if name == "" {
		writeErr(w, http.StatusBadRequest, "missing printer name")
		return
	}
	name = printerNameFor(name)
	records, err := printerHistory(name)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"records": records})
}

// handleHistoryNote sets the free-form note on one history record.
// POST /api/history/note with {"printer_name": string, "start_time": number, "note": string}
func handleHistoryNote(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	var body struct {
		PrinterName string  `json:"printer_name"`
		StartTime   float64 `json:"start_time"`
		Note        string  `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if body.PrinterName == "" || body.StartTime <= 0 {
		writeErr(w, http.StatusBadRequest, "printer_name and a positive start_time are required")
		return
	}
	note, err := history.SetNote(body.PrinterName, int64(body.StartTime), body.Note)
	if errors.Is(err, history.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no such history record")
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "note": note})
}

func isBambuPrinterConfig(p config.Printer) bool {
	if strings.TrimSpace(p.Serial) == "" {
		return false
	}
	if p.Kind() != config.KindBambu {
		return false // a Moonraker, PrusaLink, OctoPrint or Home Assistant address decides the kind
	}
	if p.IsCloud() {
		return true // the cloud reports the LAN code; its absence only disables the camera
	}
	return strings.TrimSpace(p.LANCode) != ""
}

// autoUpdateIdleWait is how long an automatic restart waits for pending acks
// and print_file jobs to finish.
const autoUpdateIdleWait = 30 * time.Minute

// waitForIdleBeforeRestart waits up to max for the command acks and print jobs
// to finish, so an update never cuts a result ack or a file transfer short.
// It reports whether the Bridge is idle.
func waitForIdleBeforeRestart(max time.Duration) bool {
	deadline := time.Now().Add(max)
	for printJobs.pendingWork() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Second)
	}
	return true
}

// autoUpdateLoop runs in the background and applies updates automatically when
// the AutoUpdate setting is enabled. It waits 2 minutes on startup (so the
// user has a chance to disable it if needed), then checks every hour.
// Seams for tests.
var (
	updateHasPending = update.HasPendingRestart
	updateRestart    = update.RestartToApply
	exitAfterUpdate  = func() { time.Sleep(700 * time.Millisecond); os.Exit(0) }
)

// applyStagedUpdate restarts into a staged update once no ack or print job is
// pending. It reports false, leaving the update staged, when the Bridge is
// still busy after idleWait: the loop then tries again on its next pass
// instead of installing a second time.
func applyStagedUpdate(idleWait time.Duration) bool {
	if !waitForIdleBeforeRestart(idleWait) {
		log.Printf("[auto-update] update staged; not restarting while an ack or a print job is pending, will try again")
		return false
	}
	log.Printf("[auto-update] update staged; restarting to apply it")
	// Separate hooks (outbox flush, instance lock release) run after the idle
	// wait above and are undone if the restart fails.
	lifecycle.RunPreRestart(preRestartTimeout)
	if err := updateRestart(); err != nil {
		lifecycle.RunRestartAborted()
		log.Printf("[auto-update] restart failed: %v", err)
		return false
	}
	exitAfterUpdate()
	return true
}

func autoUpdateLoop() {
	time.Sleep(2 * time.Minute)
	loggedReadOnly := false
	loggedDevBuild := false
	for {
		if !version.IsValid(version.AppVersion) {
			if !loggedDevBuild {
				log.Printf("[auto-update] development build (%s); update checks disabled", version.AppVersion)
				loggedDevBuild = true
			}
			time.Sleep(1 * time.Hour)
			continue
		}

		configMutex.RLock()
		enabled := configStore != nil && configStore.AutoUpdate
		configMutex.RUnlock()

		if enabled && !update.CanReplaceExecutable() {
			if !loggedReadOnly {
				log.Printf("[auto-update] unavailable in this environment: the binary location is read-only; update by pulling a new image or replacing the binary")
				loggedReadOnly = true
			}
		} else if enabled && updateHasPending() {
			// Staged on an earlier pass but the Bridge was busy: do not check
			// or install again (StartInstall refuses), just try the restart.
			applyStagedUpdate(autoUpdateIdleWait)
		} else if enabled {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			result, err := update.CheckLatest(ctx)
			cancel()
			if err != nil {
				log.Printf("[auto-update] check failed: %v", err)
			} else if result.Available && result.CanAutoInstall {
				log.Printf("[auto-update] new version %s available; downloading", result.LatestVersion)
				ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Minute)
				err = update.StartInstall(ctx2)
				cancel2()
				if err != nil {
					log.Printf("[auto-update] install failed: %v", err)
				} else {
					applyStagedUpdate(autoUpdateIdleWait)
				}
			} else if !result.Available {
				log.Printf("[auto-update] already up to date (%s)", result.CurrentVersion)
			} else {
				log.Printf("[auto-update] update available but cannot auto-install on this platform")
			}
		}

		time.Sleep(1 * time.Hour)
	}
}
