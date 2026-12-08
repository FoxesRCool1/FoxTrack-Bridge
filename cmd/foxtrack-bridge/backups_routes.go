package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"foxtrack-bridge/backup"
	"foxtrack-bridge/config"
)

// The daily config copies in <data dir>/backups, listed and restorable from
// Settings. A restore goes through resolveConfigImport, so it keeps the
// current secrets and tokens and refuses to clear the printers without
// confirmation, exactly like POST /api/config/import.

func init() {
	http.HandleFunc("/api/backups", handleBackupsList)
	http.HandleFunc("/api/backups/restore", handleBackupsRestore)
}

// configRecoveredInfo is what GET /api/config says about a config.json that
// was damaged and replaced by a backup at startup.
type configRecoveredInfo struct {
	From string `json:"from"`
	Date string `json:"date"`
	// Legacy: no backup had printers, so the old config.json next to the
	// program was loaded.
	Legacy bool `json:"legacy,omitempty"`
}

// recoveredInfo is nil when config.json loaded as it was.
func recoveredInfo() *configRecoveredInfo {
	r := config.Recovered()
	if r == nil {
		return nil
	}
	return &configRecoveredInfo{From: filepath.Base(r.From), Date: r.Date.Format(time.RFC3339), Legacy: r.Legacy}
}

// configResetInfo is set when config.json was damaged, no backup or older copy
// could be loaded, and the Bridge started with no printers. The damaged file
// was kept; the dashboard says so instead of looking like lost settings.
type configResetInfo struct {
	CorruptBackup string `json:"corrupt_backup"` // file name of the damaged copy
	Date          string `json:"date"`           // when the Bridge started empty, RFC 3339
}

var (
	configResetMu sync.Mutex
	configReset   *configResetInfo
)

// noteConfigReset records the empty start. backupPath is where the damaged
// config.json was moved.
func noteConfigReset(backupPath string, now time.Time) {
	configResetMu.Lock()
	configReset = &configResetInfo{CorruptBackup: filepath.Base(backupPath), Date: now.UTC().Format(time.RFC3339)}
	configResetMu.Unlock()
}

func configResetState() *configResetInfo {
	configResetMu.Lock()
	defer configResetMu.Unlock()
	if configReset == nil {
		return nil
	}
	cp := *configReset
	return &cp
}

func handleBackupsList(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	entries, err := backup.List(config.ConfigDir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "Could not read the backups folder ("+err.Error()+").")
		return
	}
	if entries == nil {
		entries = []backup.Entry{}
	}
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]any{"backups": entries})
}

func handleBackupsRestore(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !requireJSON(w, r) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<16))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Name                 string `json:"name"`
		ConfirmClearPrinters bool   `json:"confirm_clear_printers"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Name == "" {
		writeErr(w, http.StatusBadRequest, `Send {"name": "config-YYYY-MM-DD.json"}.`)
		return
	}
	confirmClear := req.ConfirmClearPrinters || r.URL.Query().Get("confirm_clear_printers") == "true"

	dir := config.ConfigDir()
	data, err := backup.ReadConfig(dir, req.Name)
	switch {
	case errors.Is(err, backup.ErrBadName):
		writeErr(w, http.StatusBadRequest, "That is not the name of a backup.")
		return
	case errors.Is(err, os.ErrNotExist):
		writeErr(w, http.StatusNotFound, "That backup does not exist.")
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "Could not read that backup ("+err.Error()+").")
		return
	}

	var backupName string
	ch, err := changeConfigStrict(func(oldCfg *config.Config) (*config.Config, error) {
		newCfg, err := resolveConfigImport(oldCfg, data, confirmClear)
		if err != nil {
			return nil, err
		}
		// Two copies of what is there now, so the restore can be undone: one in
		// backups/ and the one every import makes next to config.json.
		if _, err := backup.SafetyCopy(dir, time.Now()); err != nil {
			return nil, &configRefusal{http.StatusInternalServerError, "Could not save a copy of the current settings first, so nothing was changed (" + err.Error() + ")."}
		}
		var prev *config.Config
		if oldCfg != nil {
			prev = oldCfg.Clone()
		}
		backupName, err = saveBeforeImport(prev)
		if err != nil {
			return nil, &configRefusal{http.StatusInternalServerError, "Could not save a copy of the current settings first, so nothing was changed (" + err.Error() + ")."}
		}
		return newCfg, nil
	})
	var refusal *configRefusal
	if err != nil {
		switch {
		case errors.As(err, &refusal):
			writeErr(w, refusal.status, refusal.msg)
		case errors.Is(err, errRefuseClearPrinters), errors.Is(err, errDuplicatePrinterName):
			writeErr(w, http.StatusConflict, err.Error())
		case errors.Is(err, errNotABackup):
			writeErr(w, http.StatusBadRequest, "That backup is damaged and cannot be restored.")
		default:
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	if ch.SaveErr != nil {
		writeSaveRefused(w, ch.SaveErr)
		return
	}
	oldCfg, snapshot := ch.Old, ch.Saved

	config.SetRecovered(nil) // the damaged-file banner has done its job
	syncPrinterConnections(oldCfg, snapshot)
	applyImportedMQTTExport(snapshot)
	if oldCfg == nil || oldCfg.FoxTrack2APIKey != snapshot.FoxTrack2APIKey {
		wakeBridgeCommands()
	}
	json.NewEncoder(w).Encode(map[string]any{
		"status":   "ok",
		"printers": len(snapshot.Printers),
		"backup":   backupName,
	})
}
