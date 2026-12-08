//go:build headless

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"foxtrack-bridge/config"
	"foxtrack-bridge/history"
)

func seedHistory(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		r := history.Record{PrinterName: "Fox", FileName: "a.gcode", StartTime: int64(1000 + i*10), EndTime: int64(1005 + i*10), Result: "finished"}
		if i == 0 {
			r.TempSamples = []history.TempSample{{T: 0, NozzleTemp: 20, BedTemp: 20}, {T: 60, NozzleTemp: 200, BedTemp: 60}}
		}
		if i%2 == 1 {
			r.PrinterName = "Klippy"
		}
		if err := history.Append(r); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHistoryRoutePages(t *testing.T) {
	withBridgeConfig(t, &config.Config{})
	seedHistory(t, 7)

	rec := serveHandler(handleHistory, httptest.NewRequest(http.MethodGet, "/api/history?offset=2&limit=3", nil))
	if rec.Code != 200 {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Records []map[string]any `json:"records"`
		Total   int              `json:"total"`
		Offset  int              `json:"offset"`
		Limit   int              `json:"limit"`
		Pending *int             `json:"pending"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Total != 7 || out.Offset != 2 || out.Limit != 3 || len(out.Records) != 3 || out.Pending == nil || *out.Pending != 0 {
		t.Fatalf("reply = %s", rec.Body)
	}
	if out.Records[0]["start_time"].(float64) != 1040 { // newest is 1060, two skipped
		t.Errorf("first record = %v, want start 1040", out.Records[0]["start_time"])
	}
	for _, r := range out.Records {
		if _, has := r["temp_samples"]; has {
			t.Error("a page must not carry temp_samples")
		}
	}

	// The oldest record has samples; the page says how many.
	rec = serveHandler(handleHistory, httptest.NewRequest(http.MethodGet, "/api/history?limit=100&printer=Fox", nil))
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Total != 4 || out.Limit != 100 {
		t.Fatalf("Fox page: total %d limit %d", out.Total, out.Limit)
	}
	last := out.Records[len(out.Records)-1]
	if last["sample_count"] != float64(2) {
		t.Errorf("sample_count = %v, want 2", last["sample_count"])
	}

	// Default and capped limits, bad numbers.
	rec = serveHandler(handleHistory, httptest.NewRequest(http.MethodGet, "/api/history?limit=99999&offset=-4", nil))
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Limit != maxHistoryLimit || out.Offset != 0 {
		t.Errorf("limit %d offset %d", out.Limit, out.Offset)
	}
	rec = serveHandler(handleHistory, httptest.NewRequest(http.MethodGet, "/api/history", nil))
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Limit != defaultHistoryLimit {
		t.Errorf("default limit = %d", out.Limit)
	}
}

func TestHistorySamplesRoute(t *testing.T) {
	withBridgeConfig(t, &config.Config{})
	seedHistory(t, 2)

	rec := serveHandler(handleHistorySamples, httptest.NewRequest(http.MethodGet, "/api/history/samples?printer=Fox&start=1000", nil))
	if rec.Code != 200 {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Samples []history.TempSample `json:"samples"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Samples) != 2 || out.Samples[1].NozzleTemp != 200 {
		t.Fatalf("body = %s (%v)", rec.Body, err)
	}
	for url, want := range map[string]int{
		"/api/history/samples?printer=Fox&start=5":    http.StatusNotFound,
		"/api/history/samples?printer=Fox":            http.StatusBadRequest,
		"/api/history/samples?start=1000":             http.StatusBadRequest,
		"/api/history/samples?printer=Fox&start=nope": http.StatusBadRequest,
	} {
		if rec := serveHandler(handleHistorySamples, httptest.NewRequest(http.MethodGet, url, nil)); rec.Code != want {
			t.Errorf("%s: %d, want %d", url, rec.Code, want)
		}
	}
}

func TestHistoryRecoverRoute(t *testing.T) {
	withBridgeConfig(t, &config.Config{})
	seedHistory(t, 1)
	old := `[{"printer_name":"Old","file_name":"o.gcode","start_time":10,"end_time":20,"result":"finished"}]`
	src := filepath.Join(config.ConfigDir(), "history.json.corrupt-20240101-000000")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	rec := serveHandler(handleHistoryRecover, jsonPost("/api/history/recover", `{}`))
	if rec.Code != 200 {
		t.Fatalf("POST: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		OK      bool     `json:"ok"`
		Added   int      `json:"added"`
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !out.OK || out.Added != 1 ||
		len(out.Sources) != 1 || out.Sources[0] != "history.json.corrupt-20240101-000000" {
		t.Fatalf("body = %s (%v)", rec.Body, err)
	}
	if got, err := os.ReadFile(src); err != nil || string(got) != old {
		t.Error("the source file was changed")
	}
	rec = serveHandler(handleHistoryRecover, jsonPost("/api/history/recover", `{}`))
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Added != 0 {
		t.Errorf("second run added %d", out.Added)
	}
}
