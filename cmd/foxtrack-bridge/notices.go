package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"runtime"
	"sort"
	"sync"
)

// Notices are short problems the Bridge itself found and the user can fix:
// a Start at Login change that failed, or macOS refusing Local Network access.
// The tray shows them in its tooltip and Settings, General shows them as a
// banner. Each has an id so setting it again replaces it and a fix clears it.
const (
	noticeStartup      = "startup"
	noticeStartupError = "startup-error" // the Bridge could not start (startup_error.go)
	noticeLocalNetwork = "local-network"
)

const localNetworkDeniedText = "Local Network access denied. Allow FoxTrack Bridge in System Settings, Privacy & Security, Local Network."

var (
	noticeMu sync.Mutex
	notices  = map[string]string{}
)

func init() {
	http.HandleFunc("/api/notices", handleNotices)
}

func setNotice(id, text string) {
	noticeMu.Lock()
	defer noticeMu.Unlock()
	if text == "" {
		delete(notices, id)
		return
	}
	notices[id] = text
}

func clearNotice(id string) { setNotice(id, "") }

type noticeJSON struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

func currentNotices() []noticeJSON {
	noticeMu.Lock()
	defer noticeMu.Unlock()
	out := make([]noticeJSON, 0, len(notices))
	for id, t := range notices {
		out = append(out, noticeJSON{ID: id, Text: t})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func handleNotices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"notices": currentNotices()})
}

// privateNoRoute matches a failed connection to a private (LAN) address with
// EHOSTUNREACH, the error macOS gives when Local Network access is denied.
var privateNoRoute = regexp.MustCompile(`dial tcp (10\.\d+\.\d+\.\d+|192\.168\.\d+\.\d+|172\.(?:1[6-9]|2\d|3[01])\.\d+\.\d+|169\.254\.\d+\.\d+):\d+: connect: no route to host`)

// noteLogLineForLocalNetwork raises the Local Network notice when a log line
// reports a printer connection failing with EHOSTUNREACH on macOS. goos is a
// parameter so a test can run it anywhere.
func noteLogLineForLocalNetwork(goos, line string) {
	if goos != "darwin" || !privateNoRoute.MatchString(line) {
		return
	}
	setNotice(noticeLocalNetwork, localNetworkDeniedText)
}

func observeLogLine(line string) { noteLogLineForLocalNetwork(runtime.GOOS, line) }
