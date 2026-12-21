//go:build headless

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"foxtrack-bridge/config"
)

func TestSettingsNotSavedFlag(t *testing.T) {
	t.Cleanup(func() { settingsNotSaved.Store(false) })
	settingsNotSaved.Store(false)

	noteSaveResult(&os.PathError{Op: "open", Path: "config.json", Err: syscall.EROFS})
	if !settingsNotSaved.Load() {
		t.Fatal("a read-only file system did not set the flag")
	}
	body, _ := json.Marshal(redactConfig(&config.Config{}))
	if !strings.Contains(string(body), `"settings_not_saved":true`) {
		t.Errorf("GET /api/config does not report it: %s", body)
	}
	noteSaveResult(errors.New("disk full")) // another failure leaves it alone
	if !settingsNotSaved.Load() {
		t.Error("an unrelated failure cleared the flag")
	}
	noteSaveResult(nil)
	if settingsNotSaved.Load() {
		t.Error("a successful save did not clear the flag")
	}
	body, _ = json.Marshal(redactConfig(&config.Config{}))
	if strings.Contains(string(body), "settings_not_saved") {
		t.Errorf("the flag is shown while clear: %s", body)
	}
	for _, e := range []error{syscall.EACCES, syscall.EPERM, syscall.EROFS, fs.ErrPermission} {
		if !config.IsReadOnlyErr(fmt.Errorf("save: %w", e)) {
			t.Errorf("%v is not treated as read-only", e)
		}
	}
	if config.IsReadOnlyErr(syscall.ENOSPC) || config.IsReadOnlyErr(nil) {
		t.Error("a full disk is not a read-only disk")
	}
}

// A save into a folder that cannot be written sets the flag through the real
// save path, and the next good save clears it.
func TestReadOnlyFolderSetsFlagThroughSave(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write anywhere")
	}
	isolateConfigDir(t)
	t.Cleanup(func() { settingsNotSaved.Store(false) })
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()
	if err := mutateConfig(func(c *config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	dir := config.ConfigDir()
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	if err := mutateConfig(func(c *config.Config) error { c.AutoUpdate = true; return nil }); err == nil {
		t.Fatal("save into a read-only folder succeeded")
	}
	if !settingsNotSaved.Load() {
		t.Error("flag not set after a read-only save")
	}
	if liveConfig().AutoUpdate {
		t.Error("mutateConfig kept a change that was not saved")
	}
	os.Chmod(dir, 0700)
	if err := mutateConfig(func(c *config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if settingsNotSaved.Load() {
		t.Error("flag not cleared after a good save")
	}
}

// editConfig keeps the change in memory when the disk refuses it, and says so.
func TestEditConfigKeepsChangeWhenSaveFails(t *testing.T) {
	isolateConfigDir(t)
	// A folder where config.json should be makes every save fail.
	if err := os.MkdirAll(filepath.Join(config.ConfigDir(), "config.json"), 0700); err != nil {
		t.Fatal(err)
	}
	configMutex.Lock()
	configStore = &config.Config{Printers: aiPrinters()}
	configMutex.Unlock()
	ch, err := editConfig(func(c *config.Config) error { c.AutoUpdate = true; return nil })
	if err != nil || ch.SaveErr == nil {
		t.Fatalf("err = %v, save err = %v; want a save error", err, ch.SaveErr)
	}
	if !liveConfig().AutoUpdate {
		t.Error("the change was rolled back")
	}
	if err := mutateConfig(func(c *config.Config) error { c.APIKey = "x"; return nil }); err == nil || liveConfig().APIKey != "" {
		t.Errorf("mutateConfig must refuse and roll back on a failed save (err %v)", err)
	}
}

func TestDeletePrinterSnapshotsConfigFirst(t *testing.T) {
	isolateConfigDir(t)
	configMutex.Lock()
	// Names no other test uses: deleting a printer tears down per-name state.
	configStore = &config.Config{APIKey: "fox", Printers: []config.Printer{
		{ID: "p1", Name: "SnapZed", MoonrakerURL: "http://127.0.0.1:1"},
		{ID: "p2", Name: "SnapYak", MoonrakerURL: "http://127.0.0.2:1"},
	}}
	configMutex.Unlock()
	if err := mutateConfig(func(c *config.Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handlePrinterByName(rec, httptest.NewRequest(http.MethodDelete, "/api/printers/p1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("delete = %d: %s", rec.Code, rec.Body)
	}
	files, _ := filepath.Glob(filepath.Join(config.ConfigDir(), "backups", "config-before-delete-*.json"))
	if len(files) != 1 {
		t.Fatalf("snapshots = %v, want 1", files)
	}
	data, _ := os.ReadFile(files[0])
	var saved config.Config
	if err := json.Unmarshal(data, &saved); err != nil || len(saved.Printers) != 2 {
		t.Errorf("snapshot should hold both printers from before the delete: %v %+v", err, saved.Printers)
	}
	if got := savedOnDisk(t); len(got.Printers) != 1 {
		t.Errorf("config.json printers = %d, want 1", len(got.Printers))
	}
}
