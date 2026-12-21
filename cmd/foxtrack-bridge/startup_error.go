package main

import (
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/version"
)

// startupErrorFile is written into the data folder when the Bridge could not
// start, and removed after a clean start.
const startupErrorFile = "startup-error.txt"

// onStartupError, if set, receives the reason the Bridge could not start
// (the tray puts it in its tooltip). Headless leaves it nil and just logs.
var onStartupError func(reason string)

func startupErrorPath() string { return filepath.Join(config.ConfigDir(), startupErrorFile) }

// writeStartupError records reason with a timestamp, replacing any earlier one.
func writeStartupError(reason string) error {
	if err := os.MkdirAll(config.ConfigDir(), 0o755); err != nil {
		return err
	}
	line := fmt.Sprintf("%s  %s\n", time.Now().Format(time.RFC3339), reason)
	return os.WriteFile(startupErrorPath(), []byte(line), 0o644)
}

// clearStartupError removes the file after a clean start.
func clearStartupError() { _ = os.Remove(startupErrorPath()) }

// reportStartupError records the reason in the log, the file and the tray.
func reportStartupError(reason string) {
	log.Printf("ERROR: %s", reason)
	if err := writeStartupError(reason); err != nil {
		log.Printf("could not write %s: %v", startupErrorFile, err)
	}
	if onStartupError != nil {
		onStartupError(reason)
	}
}

// startupErrorHandler answers every request while the Bridge cannot start:
// the error page for browsers, {"error": ...} for /api/*, and the version so
// a second Bridge can tell this one is running.
func startupErrorHandler(reason string) http.Handler {
	page := `<!doctype html><html lang="en"><head><meta charset="utf-8">` +
		`<meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>FoxTrack Bridge could not start</title>` +
		`<style>body{font:16px/1.5 system-ui,sans-serif;max-width:40rem;margin:4rem auto;padding:0 1rem;color:#222}` +
		`h1{font-size:1.4rem}code{background:#eee;padding:.1rem .3rem;border-radius:3px}</style></head><body>` +
		`<h1>FoxTrack Bridge could not start</h1><p>` + html.EscapeString(reason) + `</p>` +
		`<p>Your printers and settings have not been changed. After you fix this, quit FoxTrack Bridge and start it again.</p>` +
		`<p>This message is also saved in <code>` + html.EscapeString(startupErrorFile) + `</code> in the data folder.</p></body></html>`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/version":
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"version": version.AppVersion})
		case strings.HasPrefix(r.URL.Path, "/api/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{"error": reason})
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, page)
		}
	})
}

// serveStartupError reports reason and serves the error page on ln until the
// listener closes. It replaces the log.Fatal exits: the process stays up so
// the user sees why, and a second Bridge still finds this one.
func serveStartupError(ln net.Listener, reason string, onListening func()) error {
	reportStartupError(reason)
	srv := &http.Server{Handler: startupErrorHandler(reason), ReadHeaderTimeout: 10 * time.Second}
	if onListening != nil {
		onListening()
	}
	return srv.Serve(ln)
}
