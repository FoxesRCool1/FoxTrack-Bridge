package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"

	"foxtrack-bridge/history"
)

const (
	defaultHistoryLimit = 100
	maxHistoryLimit     = 1000
)

func init() {
	// Open the history at startup: migrate an old history.json and resume
	// saving any print still waiting in pending-history.json.
	onStartup(func() { go history.Init() })
}

// historyPageParams reads ?offset=&limit=&printer=. A missing or bad number
// takes the default; the limit is capped.
func historyPageParams(r *http.Request) (offset, limit int, printer string) {
	q := r.URL.Query()
	limit = defaultHistoryLimit
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 {
		limit = min(n, maxHistoryLimit)
	}
	if n, err := strconv.Atoi(q.Get("offset")); err == nil && n > 0 {
		offset = n
	}
	return offset, limit, q.Get("printer")
}

// handleHistorySamples returns the temperature samples of one record.
// GET /api/history/samples?printer=<name>&start=<unix seconds>
func handleHistorySamples(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	q := r.URL.Query()
	printer := q.Get("printer")
	start, err := strconv.ParseInt(q.Get("start"), 10, 64)
	if printer == "" || err != nil || start <= 0 {
		writeErr(w, http.StatusBadRequest, "printer and a positive start are required")
		return
	}
	samples, err := history.Samples(printer, start)
	if errors.Is(err, history.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "no such history record")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"samples": samples})
}

// handleHistoryRecover merges old history files (history.json.corrupt-* and
// the daily backups) into the history. The files themselves are not touched.
// POST /api/history/recover
func handleHistoryRecover(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	added, sources, err := history.RecoverOld()
	names := make([]string, 0, len(sources))
	for _, s := range sources {
		names = append(names, filepath.Base(s))
	}
	out := map[string]interface{}{"ok": err == nil, "added": added, "sources": names}
	if err != nil {
		out["error"] = err.Error()
		w.WriteHeader(http.StatusInternalServerError)
	}
	json.NewEncoder(w).Encode(out)
}
