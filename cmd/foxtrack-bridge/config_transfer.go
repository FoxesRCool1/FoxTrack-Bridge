package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/mqttexport"
	"foxtrack-bridge/version"
)

// Settings backup and restore (Settings, General).
//
// The export is a copy of the printers and settings with every secret blanked:
// the FoxTrack tokens, printer access codes and API keys, plug, notification and
// MQTT passwords and tokens, the assistant's provider key, webhook URLs and
// logins inside printer addresses. It is a file the user
// may mail or keep in a cloud folder. A restore keeps the secret already stored
// for the same printer, channel or broker whenever the file lacks it, so a
// restore on the same install asks for nothing again. Also left out and never
// changed by an import: the dashboard password and API tokens (restoring an old
// password could lock the user out) and the linked Bambu account (its token is
// tied to this install).
//
// An import accepts the export file, or a plain config.json such as one of the
// daily copies in the backups folder.

const backupFormat = "foxtrack-bridge-backup"

type configBackup struct {
	Format     string          `json:"format"`
	Version    int             `json:"format_version"`
	App        string          `json:"app_version"`
	ExportedAt string          `json:"exported_at"`
	Config     json.RawMessage `json:"config"`
}

func init() {
	http.HandleFunc("/api/config/export", handleConfigExport)
	http.HandleFunc("/api/config/import", handleConfigImport)
}

// exportableConfig is cfg without the parts an import never restores and
// without any secret. cfg is not changed.
func exportableConfig(cfg *config.Config) *config.Config {
	out := cfg.Clone()
	out.Security = nil
	out.BambuCloud = nil
	out.APIKey, out.FoxTrack2APIKey = "", ""
	for i := range out.Printers {
		p := &out.Printers[i]
		p.LANCode, p.APIKey, p.HomeAssistantToken = "", "", ""
		for _, u := range printerURLs(p) {
			*u = stripURLLogin(*u)
		}
		if p.Plug != nil {
			p.Plug.LocalKey, p.Plug.Password, p.Plug.Token = "", "", ""
		}
	}
	if out.AI != nil {
		out.AI.APIKey = ""
	}
	if out.VirtualPrinter != nil {
		out.VirtualPrinter.APIKey = ""
	}
	if out.Notifications != nil {
		for i := range out.Notifications.Channels {
			ch := &out.Notifications.Channels[i]
			ch.Token = ""
			if notifyURLIsSecret(ch.Kind) {
				ch.URL = ""
			}
			if ch.SMTP != nil {
				ch.SMTP.Password = ""
			}
		}
	}
	if out.MQTTExport != nil {
		out.MQTTExport.Password = ""
	}
	// A login typed into any other address goes too.
	for i := range out.Printers {
		if g := out.Printers[i].Plug; g != nil {
			g.Address = stripURLLogin(g.Address)
		}
	}
	if out.AI != nil {
		out.AI.BaseURL = stripURLLogin(out.AI.BaseURL)
	}
	if out.Spoolman != nil {
		out.Spoolman.URL = stripURLLogin(out.Spoolman.URL)
	}
	if out.Notifications != nil {
		for i := range out.Notifications.Channels {
			out.Notifications.Channels[i].URL = stripURLLogin(out.Notifications.Channels[i].URL)
		}
	}
	return out
}

// notifyURLIsSecret reports whether a channel's URL is itself the credential:
// anyone who has it can post to the channel.
func notifyURLIsSecret(kind string) bool {
	switch kind {
	case "discord", "slack", "ntfy", "webhook":
		return true
	}
	return false
}

// printerURLs is every address on a printer that can carry a user:pass@ login.
func printerURLs(p *config.Printer) []*string {
	return []*string{&p.MoonrakerURL, &p.WebcamURL, &p.PrusaLinkURL, &p.HomeAssistantURL, &p.OctoPrintURL}
}

// stripURLLogin removes user:pass@ from raw. Anything else comes back unchanged.
func stripURLLogin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}

// hasURLLogin reports whether raw carries a user:pass@ login.
func hasURLLogin(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && u.User != nil
}

// keepPrinterURLLogins gives an imported printer address back the login the
// export removed, when it is the same address as the stored one. It runs before
// applyStoredSecrets, which keeps a printer's key only while its address is
// unchanged. Printers match by ID, else by name. cfg is changed, old is not.
func keepPrinterURLLogins(cfg, old *config.Config) {
	for i := range cfg.Printers {
		p := &cfg.Printers[i]
		for j := range old.Printers {
			o := &old.Printers[j]
			if (p.ID != "" && p.ID != o.ID) || (p.ID == "" && p.Name != o.Name) {
				continue
			}
			was := printerURLs(o)
			for k, u := range printerURLs(p) {
				if stripURLLogin(*was[k]) == *u {
					*u = *was[k]
				}
			}
			break
		}
	}
}

// keepImportedSecrets fills the secrets an imported file lacks from the stored
// config: the notification tokens and SMTP passwords of the same channel, and
// the MQTT password of the same broker and user. (Printer, plug and FoxTrack
// secrets go through applyStoredSecrets.) A secret is only carried over where
// it would still go to the server it was saved for. cfg is changed, old is not.
func keepImportedSecrets(cfg, old *config.Config) {
	if cfg.Notifications != nil && old.Notifications != nil {
		oldCh := make(map[string]config.NotifyChannel, len(old.Notifications.Channels))
		for _, ch := range old.Notifications.Channels {
			oldCh[ch.ID] = ch
		}
		for i := range cfg.Notifications.Channels {
			ch := &cfg.Notifications.Channels[i]
			prev, ok := oldCh[ch.ID]
			if !ok || prev.Kind != ch.Kind {
				continue
			}
			if ch.URL == "" && notifyURLIsSecret(ch.Kind) {
				ch.URL = prev.URL // the export left it out
			}
			// Kinds without a URL have it blank on both sides, so this holds
			// their token; a changed URL must be given its token again.
			if ch.Token == "" && strings.TrimSpace(prev.URL) == strings.TrimSpace(ch.URL) {
				ch.Token = prev.Token
			}
			if ch.SMTP != nil && prev.SMTP != nil && ch.SMTP.Password == "" &&
				ch.SMTP.Host == prev.SMTP.Host && ch.SMTP.Username == prev.SMTP.Username {
				ch.SMTP.Password = prev.SMTP.Password
			}
		}
	}
	if m, o := cfg.MQTTExport, old.MQTTExport; m != nil && o != nil && m.Password == "" &&
		m.Broker == o.Broker && m.Username == o.Username {
		m.Password = o.Password
	}
}

func handleConfigExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	configMutex.RLock()
	var cfg *config.Config
	var secrets []string
	if configStore != nil {
		cfg = exportableConfig(configStore)
		secrets = exportSecrets(configStore)
	} else {
		cfg = &config.Config{Printers: []config.Printer{}}
	}
	configMutex.RUnlock()
	inner, err := json.Marshal(cfg)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Last line of defence: a backup is a file people share, so none of the
	// stored secrets may be in it, whatever field a future change forgot.
	for _, sec := range secrets {
		// A whole value, not a piece of text: a short secret must not match
		// inside an unrelated word.
		q, _ := json.Marshal(sec)
		if strings.Contains(string(inner), string(q)) {
			log.Printf("ERROR: the settings backup was refused: it would contain a stored secret")
			writeErr(w, http.StatusInternalServerError, "The backup was not made: it would have contained a password or key. Please report this.")
			return
		}
	}
	now := time.Now()
	data, err := json.MarshalIndent(configBackup{
		Format:     backupFormat,
		Version:    1,
		App:        version.AppVersion,
		ExportedAt: now.UTC().Format(time.RFC3339),
		Config:     inner,
	}, "", "  ")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="foxtrack-bridge-backup-%s.json"`, now.Format("2006-01-02")))
	w.Write(data)
}

var errNotABackup = errors.New("This file is not a FoxTrack Bridge backup or config.json.")

// parseConfigBackup reads an export file or a plain config.json. It reports
// whether the file named a printer list at all, so an unrelated JSON file is
// refused instead of being read as "no printers".
func parseConfigBackup(body []byte) (*config.Config, error) {
	var head struct {
		Format string          `json:"format"`
		Config json.RawMessage `json:"config"`
	}
	if err := json.Unmarshal(body, &head); err != nil {
		return nil, errNotABackup
	}
	inner := body
	if head.Format != "" {
		if head.Format != backupFormat || len(head.Config) == 0 {
			return nil, errNotABackup
		}
		inner = head.Config
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(inner, &raw); err != nil {
		return nil, errNotABackup
	}
	if _, ok := raw["printers"]; !ok {
		return nil, errNotABackup
	}
	cfg, err := config.ParseConfig(inner) // keeps keys this build does not know
	if err != nil {
		return nil, errNotABackup
	}
	if cfg.Printers == nil {
		cfg.Printers = []config.Printer{}
	}
	return cfg, nil
}

// safePrinterID reports an ID of letters, digits, "-", "_" and "." only, at
// most 64 long. "" is safe: it means no ID yet.
func safePrinterID(id string) bool {
	if len(id) > 64 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// resolveConfigImport builds the config an import would store. old is not
// mutated. Like POST /api/config it refuses to replace saved printers with an
// empty list unless confirmClear is set.
func resolveConfigImport(old *config.Config, body []byte, confirmClear bool) (*config.Config, error) {
	cfg, err := parseConfigBackup(body)
	if err != nil {
		return nil, err
	}
	if len(cfg.Printers) == 0 && old != nil && len(old.Printers) > 0 && !confirmClear {
		return nil, errRefuseClearPrinters
	}
	if err := rejectDuplicateNames(cfg.Printers); err != nil {
		return nil, err
	}
	var oldPrinters []config.Printer
	if old != nil {
		oldPrinters = old.Printers
	}
	if err := rejectNewlyBlankNames(oldPrinters, cfg.Printers); err != nil {
		return nil, err
	}
	for i := range cfg.Printers {
		cfg.Printers[i].Plug = normalizePlug(cfg.Printers[i].Plug)
	}
	if old != nil {
		// The export carries no secrets, and an older config.json may predate
		// a FoxTrack key; restoring either must not unlink FoxTrack or ask for
		// every code again. A blank secret keeps the stored one (same rule as
		// POST /api/config), printers matched by ID, else by name.
		keepPrinterURLLogins(cfg, old)
		applyStoredSecrets(cfg, old)
		keepImportedSecrets(cfg, old)
		// A token already linked to FoxTrack stays linked: an older file must
		// not roll the account back to a token that may since have been revoked.
		if old.FoxTrack2APIKey != "" {
			cfg.FoxTrack2APIKey = old.FoxTrack2APIKey
		}
		if old.APIKey != "" {
			cfg.APIKey = old.APIKey
		}
		keepAbsentFeatureBlocks(cfg, old)
		cfg.Security = old.Security
		cfg.BambuCloud = old.BambuCloud
		cfg.AI = mergeImportedAI(cfg.AI, old.AI)
	} else {
		// Nothing stored to merge: the file's own settings, keys included, stand.
		cfg.Security, cfg.BambuCloud = nil, nil
	}
	// A printer ID goes into URLs and page markup. One with other characters
	// (a hand-edited file) is dropped here and replaced below.
	for i := range cfg.Printers {
		if !safePrinterID(cfg.Printers[i].ID) {
			cfg.Printers[i].ID = ""
		}
	}
	// After the secrets pass: a file from before printer IDs matches the stored
	// printers by name and takes their IDs; only the rest get a new one.
	assignMissingIDs(cfg.Printers)
	mergeVirtualPrinter(cfg, old, cfg.VirtualPrinter != nil)
	config.CarryUnknown(cfg, old) // keys only a newer build knows stay
	return cfg, nil
}

// keepAbsentFeatureBlocks keeps the current notifications, Spoolman, costs,
// maintenance, MQTT export, metrics and timelapse settings when the file has
// no such block: a backup from before a feature existed must not switch it
// off. A block the file does carry replaces the current one.
func keepAbsentFeatureBlocks(cfg, old *config.Config) {
	if cfg.Notifications == nil {
		cfg.Notifications = old.Notifications
	}
	if cfg.Spoolman == nil {
		cfg.Spoolman = old.Spoolman
	}
	if cfg.Costs == nil {
		cfg.Costs = old.Costs
	}
	if cfg.Maintenance == nil {
		cfg.Maintenance = old.Maintenance
	}
	if cfg.MQTTExport == nil {
		cfg.MQTTExport = old.MQTTExport
	}
	if cfg.Metrics == nil {
		cfg.Metrics = old.Metrics
	}
	if cfg.Timelapse == nil {
		cfg.Timelapse = old.Timelapse
	}
}

// mergeImportedAI keeps the key the imported file carries (a plain config.json
// has one; an export never does, and it stays with the file's own provider).
// Where the file has none, the stored key fills in only when the imported
// settings point at the same provider, so the key never goes to a server it
// was not saved for. A file without an assistant block keeps the current one.
func mergeImportedAI(in, old *config.AI) *config.AI {
	if in == nil {
		return old
	}
	out := *in
	trim := func(s string) string { return strings.TrimRight(strings.TrimSpace(s), "/") }
	if out.APIKey == "" && old != nil && old.Preset == in.Preset && trim(old.BaseURL) == trim(in.BaseURL) {
		out.APIKey = old.APIKey
	}
	return &out
}

// saveBeforeImport writes the current config next to config.json so an import
// can always be undone by hand. Returns the file name.
func saveBeforeImport(cfg *config.Config) (string, error) {
	if cfg == nil {
		return "", nil
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	name := "config.json.before-import-" + time.Now().Format("20060102-150405.000")
	dir := config.ConfigDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := config.WriteFileAtomic(filepath.Join(dir, name), data, 0600); err != nil {
		return "", err
	}
	pruneBeforeImportFiles(dir, 5)
	return name, nil
}

// pruneBeforeImportFiles keeps the newest keep "before-import" copies in dir
// and removes the rest. Failures are logged, never returned.
func pruneBeforeImportFiles(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("ERROR: could not list %s to prune old imports: %v", dir, err)
		return
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "config.json.before-import-") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for i := 0; i < len(names)-keep; i++ {
		if err := os.Remove(filepath.Join(dir, names[i])); err != nil {
			log.Printf("ERROR: could not remove old import copy %s: %v", names[i], err)
		}
	}
}

func handleConfigImport(w http.ResponseWriter, r *http.Request) {
	jsonHeaders(w)
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !requireJSON(w, r) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	confirmClear := r.URL.Query().Get("confirm_clear_printers") == "true"

	// Applied only once the file is written: a failed save leaves the stored
	// config as it was.
	var backupName string
	ch, err := changeConfigStrict(func(oldCfg *config.Config) (*config.Config, error) {
		newCfg, err := resolveConfigImport(oldCfg, body, confirmClear)
		if err != nil {
			return nil, err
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

// applyImportedMQTTExport starts, restarts or stops the Home Assistant export
// for the imported settings, the same way its own Settings save does.
func applyImportedMQTTExport(cfg *config.Config) {
	var c config.MQTTExport
	if cfg.MQTTExport != nil {
		c = *cfg.MQTTExport
	}
	resolved, err := mqttexport.Resolve(c)
	if err != nil || !resolved.Enabled {
		mqttExporter.Apply(config.MQTTExport{})
		return
	}
	mqttExporter.Apply(ensureMQTTBridgeID(resolved))
}
