package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foxtrack-bridge/config"
)

func useBackupsStore(t *testing.T, cur *config.Config) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv(config.DataDirEnv, "")
	dir := config.ConfigDir()
	if err := os.MkdirAll(filepath.Join(dir, "backups"), 0700); err != nil {
		t.Fatal(err)
	}
	configMutex.Lock()
	saved := configStore
	configStore = cur
	configMutex.Unlock()
	t.Cleanup(func() {
		configMutex.Lock()
		configStore = saved
		configMutex.Unlock()
		config.SetRecovered(nil)
	})
	return dir
}

func postRestore(body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/backups/restore", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handleBackupsRestore(rec, req)
	return rec
}

func TestBackupsRestoreRoute(t *testing.T) {
	cur := &config.Config{APIKey: "keep-me", Printers: []config.Printer{{ID: "cur", Name: "Current", IP: "10.0.0.9"}}}
	dir := useBackupsStore(t, cur)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"printers":[{"id":"cur","name":"Current"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	backupBody := `{"api_key":"old","future_key":{"x":1},"printers":[{"id":"b1","name":"Backed up","ip":"10.0.0.2","future_printer_key":true}]}`
	if err := os.WriteFile(filepath.Join(dir, "backups", "config-2026-12-01.json"), []byte(backupBody), 0600); err != nil {
		t.Fatal(err)
	}
	config.SetRecovered(&config.Recovery{From: "x/config-2026-12-01.json", Date: time.Now()})

	rec := httptest.NewRecorder()
	handleBackupsList(rec, httptest.NewRequest("GET", "/api/backups", nil))
	var list struct {
		Backups []struct {
			Name     string `json:"name"`
			Printers int    `json:"printers"`
			Valid    bool   `json:"valid"`
		} `json:"backups"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Backups) != 1 ||
		list.Backups[0].Name != "config-2026-12-01.json" || list.Backups[0].Printers != 1 || !list.Backups[0].Valid {
		t.Fatalf("list = %s (%v)", rec.Body.String(), err)
	}

	rec = postRestore(`{"name":"config-2026-12-01.json"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status %d: %s", rec.Code, rec.Body.String())
	}
	configMutex.RLock()
	got := configStore
	configMutex.RUnlock()
	if len(got.Printers) != 1 || got.Printers[0].ID != "b1" {
		t.Fatalf("restored printers = %+v", got.Printers)
	}
	if got.APIKey != "keep-me" {
		t.Fatalf("the stored FoxTrack key must survive a restore, got %q", got.APIKey)
	}
	onDisk, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	for _, want := range []string{`"Backed up"`, `"future_key"`, `"future_printer_key": true`} {
		if !strings.Contains(string(onDisk), want) {
			t.Fatalf("config.json lacks %s:\n%s", want, onDisk)
		}
	}
	safety, _ := filepath.Glob(filepath.Join(dir, "backups", "config-before-restore-*.json"))
	if len(safety) != 1 {
		t.Fatalf("safety copies = %v", safety)
	}
	if kept, _ := os.ReadFile(safety[0]); !strings.Contains(string(kept), `"Current"`) {
		t.Fatalf("safety copy = %s", kept)
	}
	if config.Recovered() != nil {
		t.Fatalf("the recovery banner should clear after a restore")
	}
}

func TestBackupsRestoreRefusesTraversalAndBadInput(t *testing.T) {
	dir := useBackupsStore(t, &config.Config{Printers: []config.Printer{{ID: "cur", Name: "Current"}}})
	if err := os.WriteFile(filepath.Join(dir, "evil.json"), []byte(`{"printers":[{"name":"Evil"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../evil.json", "..", "/etc/passwd", `..\evil.json`, "evil.json", "config.json"} {
		b, _ := json.Marshal(map[string]string{"name": name})
		if rec := postRestore(string(b)); rec.Code != http.StatusBadRequest {
			t.Errorf("name %q: status %d, want 400: %s", name, rec.Code, rec.Body.String())
		}
	}
	if rec := postRestore(`{"name":"config-2030-01-01.json"}`); rec.Code != http.StatusNotFound {
		t.Errorf("missing backup: status %d, want 404", rec.Code)
	}
	if rec := postRestore(`{}`); rec.Code != http.StatusBadRequest {
		t.Errorf("no name: status %d", rec.Code)
	}
	// method and content type
	rec := httptest.NewRecorder()
	handleBackupsRestore(rec, httptest.NewRequest("GET", "/api/backups/restore", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET restore: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	handleBackupsRestore(rec, httptest.NewRequest("POST", "/api/backups/restore", strings.NewReader(`{"name":"x"}`)))
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("no content type: %d", rec.Code)
	}
	configMutex.RLock()
	defer configMutex.RUnlock()
	if configStore.Printers[0].ID != "cur" {
		t.Fatalf("a refused restore changed the config")
	}
}

func TestBackupsRestoreRefusesToClearPrinters(t *testing.T) {
	dir := useBackupsStore(t, &config.Config{Printers: []config.Printer{{ID: "cur", Name: "Current"}}})
	os.WriteFile(filepath.Join(dir, "backups", "config-2026-12-01.json"), []byte(`{"printers":[]}`), 0600)
	if rec := postRestore(`{"name":"config-2026-12-01.json"}`); rec.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409: %s", rec.Code, rec.Body.String())
	}
	configMutex.RLock()
	defer configMutex.RUnlock()
	if len(configStore.Printers) != 1 {
		t.Fatalf("printers were cleared")
	}
}

func TestGetConfigReportsRecovery(t *testing.T) {
	useBackupsStore(t, &config.Config{Printers: []config.Printer{{ID: "a", Name: "A"}}})
	get := func() map[string]any {
		rec := httptest.NewRecorder()
		handleConfig(rec, httptest.NewRequest("GET", "/api/config", nil))
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	if _, ok := get()["config_recovered"]; ok {
		t.Fatalf("config_recovered present with nothing recovered")
	}
	d := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	config.SetRecovered(&config.Recovery{From: "/data/backups/config-2026-12-01.json", Date: d})
	rc, _ := get()["config_recovered"].(map[string]any)
	if rc["from"] != "config-2026-12-01.json" || rc["date"] != d.Format(time.RFC3339) {
		t.Fatalf("config_recovered = %v", rc)
	}
	config.SetRecovered(nil)

	if _, ok := get()["config_reset"]; ok {
		t.Fatalf("config_reset present without an empty start")
	}
	noteConfigReset("/data/config.json.corrupt-20261201-120000", d)
	defer func() { configResetMu.Lock(); configReset = nil; configResetMu.Unlock() }()
	cr, _ := get()["config_reset"].(map[string]any)
	if cr["corrupt_backup"] != "config.json.corrupt-20261201-120000" || cr["date"] != d.Format(time.RFC3339) {
		t.Fatalf("config_reset = %v", cr)
	}
}

func TestResolveConfigUpdateKeepsUnknownKeys(t *testing.T) {
	old, err := config.ParseConfig([]byte(`{"api_key":"k","future":{"a":1},"printers":[{"id":"p1","name":"M","future_p":"yes"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	// Partial update (no printers key) and a full replace that renames the printer.
	for _, body := range []string{`{"auto_update":true}`, `{"printers":[{"id":"p1","name":"Renamed"}]}`} {
		next, err := resolveConfigUpdate(old, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(next.Clone())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"future":{"a":1}`) || !strings.Contains(string(data), `"future_p":"yes"`) {
			t.Fatalf("body %s dropped unknown keys: %s", body, data)
		}
	}
	// A key echoed in the request body is not stored.
	next, _ := resolveConfigUpdate(old, []byte(`{"printers":[{"id":"p1","name":"M","lan_code_set":true}]}`))
	if data, _ := json.Marshal(next); strings.Contains(string(data), "lan_code_set") {
		t.Fatalf("a request-body key was stored: %s", data)
	}
}
