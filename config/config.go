package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foxtrack-bridge/version"
)

type Config struct {
	// gen orders snapshots: Clone stamps each copy with a higher number than
	// any before it, and SaveConfig uses that to never write an older snapshot
	// over a newer one. Unexported, so it is never written to config.json.
	gen uint64

	// extra holds the top-level keys this build does not know, kept as read so
	// SaveConfig writes them back. A key a newer build added then survives a
	// save by this one. Unexported: never part of an API body.
	extra map[string]json.RawMessage

	// WrittenBy is the app version that last saved the file. A newer version
	// than this build means the file came from a newer build (a downgrade).
	WrittenBy string `json:"written_by,omitempty"`

	APIKey          string    `json:"api_key"`
	FoxTrack2APIKey string    `json:"foxtrack2_api_key,omitempty"`
	Printers        []Printer `json:"printers"`
	AutoUpdate      bool      `json:"auto_update,omitempty"`
	// UpdateChannel picks which releases the updater offers: "" (missing) or
	// "stable" reads only the latest stable release; "beta" also offers
	// prereleases (-beta.N, -rc.N). Optional and additive.
	UpdateChannel string `json:"update_channel,omitempty"`
	// ListenLocalOnly binds the dashboard to 127.0.0.1 only. Off by default
	// (every interface, as before); takes effect on the next start.
	ListenLocalOnly bool `json:"listen_local_only,omitempty"`
	// BambuCloud is the linked Bambu Lab account, if any. Optional and
	// additive: a config without it keeps loading unchanged.
	BambuCloud *BambuCloud `json:"bambu_cloud,omitempty"`
	// AI is the assistant's provider settings, if the user has configured one.
	// Optional and additive: a config without it keeps loading unchanged, and
	// the assistant simply stays off.
	AI *AI `json:"ai,omitempty"`
	// VirtualPrinter is the OctoPrint look-alike that slicers upload to.
	// Optional and additive: absent means off.
	VirtualPrinter *VirtualPrinter `json:"virtual_printer,omitempty"`

	// Standalone features (features.go). Optional and additive.
	Security      *Security      `json:"security,omitempty"`
	Notifications *Notifications `json:"notifications,omitempty"`
	Spoolman      *Spoolman      `json:"spoolman,omitempty"`
	Costs         *Costs         `json:"costs,omitempty"`
	Maintenance   *Maintenance   `json:"maintenance,omitempty"`
	MQTTExport    *MQTTExport    `json:"mqtt_export,omitempty"`
	Metrics       *Metrics       `json:"metrics,omitempty"`
	Timelapse     *Timelapse     `json:"timelapse,omitempty"`

	// DebugLog writes the chatty per-report log lines too. Optional and
	// additive: missing means off. FOXTRACK_BRIDGE_DEBUG=1 does the same.
	DebugLog bool `json:"debug_log,omitempty"`
}

// VirtualPrinter pretends to be an OctoPrint server on its own port, so
// OrcaSlicer and PrusaSlicer can send a sliced file with their built-in
// OctoPrint upload. The file goes to FoxTrack, never to a printer. APIKey is
// what the user types into the slicer, so the dashboard shows it; it only
// guards a LAN port and is not a FoxTrack secret.
type VirtualPrinter struct {
	Enabled bool   `json:"enabled,omitempty"`
	Port    int    `json:"port,omitempty"` // default 8090
	APIKey  string `json:"api_key,omitempty"`
}

// DefaultVirtualPrinterPort is used when Port is 0.
const DefaultVirtualPrinterPort = 8090

// PortOrDefault returns the port to listen on.
func (v *VirtualPrinter) PortOrDefault() int {
	if v == nil || v.Port <= 0 || v.Port > 65535 {
		return DefaultVirtualPrinterPort
	}
	return v.Port
}

// NewVirtualPrinterKey makes the random key the slicer must send: 32 hex chars.
func NewVirtualPrinterKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(time.Now().String()))[:32]
	}
	return hex.EncodeToString(b)
}

// Plug is the smart plug a printer is powered through. Address is a host or
// host:port on the LAN; the Bridge never talks to a plug maker's cloud.
type Plug struct {
	Kind    string `json:"kind"` // one of the Plug* kinds below
	Address string `json:"address"`
	// Tuya (Smart Life): the device ID and 16-character local key from the
	// tinytuya wizard, and the protocol version ("3.3", "3.4", "3.5"; empty is
	// auto). Meross: LocalKey is the optional Meross key, and MAC the plug's
	// MAC address for models that encrypt local traffic. LocalKey is a
	// secret: never sent to the dashboard.
	DeviceID string `json:"device_id,omitempty"`
	LocalKey string `json:"local_key,omitempty"`
	Version  string `json:"version,omitempty"`
	MAC      string `json:"mac,omitempty"`
	// Username, Password and Token also serve myStrom (Token: its API token).
	// Username and Password: the TP-Link account for Tapo and newer Kasa
	// firmware, or an ESPHome web server login. Password is a secret.
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// Home Assistant: Address is the HA URL, Token a long-lived access token
	// (a secret), Entity the switch and PowerEntity an optional watts sensor.
	// ESPHome uses Entity and PowerEntity to pick among several entities.
	Token       string `json:"token,omitempty"`
	Entity      string `json:"entity,omitempty"`
	PowerEntity string `json:"power_entity,omitempty"`
	// AutoOff turns the plug off after a print ends, once the printer has
	// been idle for AutoOffDelayMinutes and the nozzle is cool.
	AutoOff             bool `json:"auto_off,omitempty"`
	AutoOffDelayMinutes int  `json:"auto_off_delay_minutes,omitempty"` // default 10
}

// Plug kinds.
const (
	PlugShelly  = "shelly"
	PlugTasmota = "tasmota"
	PlugKasa    = "kasa"
	PlugTuya    = "tuya"
	PlugTapo    = "tapo"
	PlugESPHome = "esphome"
	PlugHA      = "home_assistant"
	PlugMyStrom = "mystrom"
	PlugWiZ     = "wiz"
	PlugSonoff  = "sonoff"
	PlugMeross  = "meross"
)

// DefaultAutoOffDelayMinutes is used when AutoOffDelayMinutes is 0.
const DefaultAutoOffDelayMinutes = 10

// Configured reports whether there is a plug to poll.
func (g *Plug) Configured() bool {
	return g != nil && strings.TrimSpace(g.Address) != "" && strings.TrimSpace(g.Kind) != ""
}

// Delay is the auto-off wait after a print.
func (g *Plug) Delay() time.Duration {
	if g == nil || g.AutoOffDelayMinutes <= 0 {
		return time.Duration(DefaultAutoOffDelayMinutes) * time.Minute
	}
	return time.Duration(g.AutoOffDelayMinutes) * time.Minute
}

// AI holds the settings for the built-in assistant. The Bridge ships with none
// of this: until a user fills it in, Enabled is false and the assistant is off.
//
// APIKey is a secret and must never leave the server (see redactConfig in
// server.go). It is the user's own provider key, billed to them, and the
// request goes out from this machine straight to the provider. Nothing about
// the assistant passes through FoxTrack.
type AI struct {
	Enabled bool   `json:"enabled,omitempty"`
	Preset  string `json:"preset,omitempty"`   // openai | gemini | anthropic | custom | local
	BaseURL string `json:"base_url,omitempty"` // required for custom and local; ignored otherwise
	Model   string `json:"model,omitempty"`
	APIKey  string `json:"api_key,omitempty"` // secret
	// AllowCamera lets the assistant fetch a still frame from a printer camera
	// and send it to the provider. Off by default and deliberately separate
	// from Enabled: with a cloud provider this puts a picture of the user's
	// printer on someone else's server, which is a decision they have to make
	// on purpose rather than inherit from turning the assistant on.
	AllowCamera bool `json:"allow_camera,omitempty"`
	// WatchFailures has the assistant look at each printing printer's camera
	// every WatchEveryMin minutes (default 5) and send a notification when
	// it sees a failed print twice in a row. Needs AllowCamera. Optional and
	// additive; it never pauses or stops a print.
	WatchFailures bool `json:"watch_failures,omitempty"`
	WatchEveryMin int  `json:"watch_every_min,omitempty"`
}

// Configured reports whether there is enough here to call a provider at all.
// A local server needs no key, so the key is only required off-loopback.
func (a *AI) Configured() bool {
	if a == nil || !a.Enabled || a.Model == "" {
		return false
	}
	if a.Preset == "custom" || a.Preset == "local" {
		return a.BaseURL != ""
	}
	return a.Preset != "" && a.APIKey != ""
}

// BambuCloud holds one signed-in Bambu Lab account. AccessToken is a secret
// and must never leave the server (see redactConfig in server.go). Times are
// unix seconds. Bambu issues tokens for about 90 days and offers no refresh,
// so ExpiresAt is when the user has to sign in again.
type BambuCloud struct {
	Region       string `json:"region,omitempty"` // "global" (default) or "cn"
	Email        string `json:"email,omitempty"`
	AccessToken  string `json:"access_token,omitempty"`
	MQTTUsername string `json:"mqtt_username,omitempty"` // u_<uid>
	IssuedAt     int64  `json:"token_issued_at,omitempty"`
	ExpiresAt    int64  `json:"token_expires_at,omitempty"`
}

// Linked reports whether an account token is stored.
func (b *BambuCloud) Linked() bool {
	return b != nil && b.AccessToken != ""
}

// Expired reports whether the stored token is past its expiry.
func (b *BambuCloud) Expired(now int64) bool {
	return b != nil && b.ExpiresAt > 0 && now >= b.ExpiresAt
}

type Printer struct {
	ID           string `json:"id,omitempty"`
	Name         string `json:"name"`
	IP           string `json:"ip,omitempty"`
	Serial       string `json:"serial,omitempty"`
	LANCode      string `json:"lan_code,omitempty"`
	MoonrakerURL string `json:"moonraker_url,omitempty"`
	APIKey       string `json:"api_key,omitempty"`
	WebcamURL    string `json:"webcam_url,omitempty"`
	// PreviousNames accumulates every name this printer has been renamed from,
	// so history lookups can still find prints made under an old name. Always
	// empty until the edit-printer feature starts appending to it on rename.
	PreviousNames []string `json:"previous_names,omitempty"`
	// CameraHidden hides this printer's camera on the dashboard only. It does not
	// affect snapshot sends. Zero value is false, so existing configs stay visible.
	CameraHidden bool `json:"camera_hidden,omitempty"`
	// Connection selects how a Bambu printer is reached: "" or "lan" is the
	// printer's own MQTT broker (LAN mode), "cloud" is Bambu Cloud. The zero
	// value keeps every existing config on LAN. Klipper printers ignore it.
	Connection string `json:"connection,omitempty"`
	// PrusaLinkURL marks a Prusa printer reached through PrusaLink (MK4, XL,
	// MINI, Core One), e.g. http://192.168.1.50. APIKey is sent as X-Api-Key.
	PrusaLinkURL string `json:"prusalink_url,omitempty"`
	// Home Assistant printers are read-only: their status comes from entities
	// the user maps. HomeAssistantToken is a long-lived access token, a secret
	// (see redactPrinter in server.go). Only the state entity is required.
	HomeAssistantURL   string `json:"home_assistant_url,omitempty"`
	HomeAssistantToken string `json:"home_assistant_token,omitempty"`
	HAStateEntity      string `json:"ha_state_entity,omitempty"`
	HAProgressEntity   string `json:"ha_progress_entity,omitempty"`
	HANozzleEntity     string `json:"ha_nozzle_entity,omitempty"`
	HABedEntity        string `json:"ha_bed_entity,omitempty"`
	HAFileEntity       string `json:"ha_file_entity,omitempty"`
	HARemainingEntity  string `json:"ha_remaining_entity,omitempty"`
	// OctoPrintURL marks an OctoPrint printer, e.g. http://octopi.local.
	// APIKey is sent as X-Api-Key, as for PrusaLink.
	OctoPrintURL string `json:"octoprint_url,omitempty"`
	// Plug is the smart plug this printer is powered through, if any.
	// Optional and additive: a printer without it keeps loading unchanged.
	Plug *Plug `json:"plug,omitempty"`

	// extra holds the keys of this printer that this build does not know, kept
	// as read so a save writes them back (see Config.extra).
	extra map[string]json.RawMessage
}

// Printer kinds, as sent to FoxTrack in printer_kind.
const (
	KindBambu         = "bambu"
	KindKlipper       = "klipper"
	KindPrusaLink     = "prusalink"
	KindOctoPrint     = "octoprint"
	KindHomeAssistant = "home_assistant"
)

// Kind says how the printer is reached. A connection URL decides it, checked
// in this order; a printer with none is a Bambu printer.
func (p Printer) Kind() string {
	switch {
	case strings.TrimSpace(p.MoonrakerURL) != "":
		return KindKlipper
	case strings.TrimSpace(p.PrusaLinkURL) != "":
		return KindPrusaLink
	case strings.TrimSpace(p.OctoPrintURL) != "":
		return KindOctoPrint
	case strings.TrimSpace(p.HomeAssistantURL) != "":
		return KindHomeAssistant
	}
	return KindBambu
}

// KindLabel is the kind in words a person reads, for messages.
func (p Printer) KindLabel() string {
	switch p.Kind() {
	case KindKlipper:
		return "Klipper"
	case KindPrusaLink:
		return "PrusaLink"
	case KindOctoPrint:
		return "OctoPrint"
	case KindHomeAssistant:
		return "Home Assistant"
	}
	return "Bambu Lab"
}

// HasPlug reports whether a smart plug is set for this printer.
func (p Printer) HasPlug() bool { return p.Plug.Configured() }

// ConnectionCloud marks a Bambu printer reached through Bambu Cloud.
const ConnectionCloud = "cloud"

// IsCloud reports whether the printer is reached through Bambu Cloud.
func (p Printer) IsCloud() bool {
	return p.Connection == ConnectionCloud
}

// RelayIdentity is how FoxTrack keys this printer. A Bambu printer is its
// serial. Any other kind is its stable config ID (the name changes on a
// rename, and two printers can share a Klipper address). legacy is what
// FoxTrack keyed the printer on before stable IDs, the name, sent as
// X-Printer-Legacy-Id so FoxTrack can re-key the printer it already has.
// FoxTrack matches the whole header exactly and refuses one over 128 bytes, so
// a name longer than that gives a blank legacy. It is blank for Bambu, and for
// a printer with no ID yet, which falls back to its name as before.
func (p Printer) RelayIdentity() (serial, legacy string) {
	if p.Kind() == KindBambu && strings.TrimSpace(p.Serial) != "" {
		return p.Serial, ""
	}
	if p.ID == "" {
		return p.Name, ""
	}
	legacy = p.Name
	if len(legacy) > 128 {
		legacy = ""
	}
	return p.ID, legacy
}

// NewPrinterID returns a fresh, server-generated printer ID: 16 random bytes,
// hex-encoded. Assigned once on creation (or backfilled on first load for a
// pre-existing printer) and never changed afterward.
func NewPrinterID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand.Read failing means the OS entropy source is broken, which is
		// extremely rare, but fall back to a timestamp-derived ID rather than
		// leaving the printer with no identity at all.
		return "fallback-" + hex.EncodeToString([]byte(time.Now().String()))[:32]
	}
	return hex.EncodeToString(b)
}

// Clone returns a deep copy of c. The printer slice, each printer's
// PreviousNames, and the Bambu account block are all copied, so the result
// shares no memory with c. Callers snapshot the live config under the mutex and
// then read or save the snapshot with the lock released: marshalling the live
// config unlocked races with any handler that is adding or removing a printer,
// and a torn marshal would write a partial printer list to disk.
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c
	out.gen = cloneGen.Add(1)
	out.extra = cloneRaw(c.extra)
	if c.Printers != nil {
		out.Printers = make([]Printer, len(c.Printers))
		copy(out.Printers, c.Printers)
		for i := range out.Printers {
			if names := c.Printers[i].PreviousNames; names != nil {
				out.Printers[i].PreviousNames = append([]string(nil), names...)
			}
			out.Printers[i].extra = cloneRaw(c.Printers[i].extra)
			if g := c.Printers[i].Plug; g != nil {
				cp := *g
				out.Printers[i].Plug = &cp
			}
		}
	}
	if c.BambuCloud != nil {
		bc := *c.BambuCloud
		out.BambuCloud = &bc
	}
	if c.AI != nil {
		ai := *c.AI
		out.AI = &ai
	}
	if c.VirtualPrinter != nil {
		vp := *c.VirtualPrinter
		out.VirtualPrinter = &vp
	}
	cloneFeatureBlocks(&out, c)
	return &out
}

// legacyConfigPath is the old location used by previous builds.
func legacyConfigPath() string {
	exe, err := os.Executable()
	if err != nil {
		return filepath.Join("config", "config.json")
	}
	return filepath.Join(filepath.Dir(exe), "config", "config.json")
}

// configPath returns the preferred persistent user config location. It is
// always inside ConfigDir, so --data-dir moves it with everything else.
func configPath() string {
	return filepath.Join(ConfigDir(), "config.json")
}

// ErrCorrupt wraps a config file that was read but could not be parsed. Only
// then may the caller move the file aside; any other read error (permissions,
// a directory in the way) must not cost the user a good file.
var ErrCorrupt = errors.New("config file is corrupt")

// legacyConfigAbsent reports whether reading the old location failed because no
// config can be there: the file is missing, or something that is not a folder
// sits where its "config" folder would be (a program named "config" next to the
// binary, say). Any other failure means a file that exists but cannot be read.
func legacyConfigAbsent(legacyPath string, err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	fi, statErr := os.Stat(filepath.Dir(legacyPath))
	return statErr == nil && !fi.IsDir()
}

func LoadConfig() (*Config, error) {
	preferredPath := configPath()
	legacyPath := legacyConfigPath()
	// fromLegacy: the config in memory came from the old location, so it has to
	// be written to the preferred one.
	fromLegacy := false
	data, err := os.ReadFile(preferredPath)
	if errors.Is(err, os.ErrNotExist) && DataDirOverridden() {
		return nil, err // a chosen data folder never reads the legacy location
	}
	if errors.Is(err, os.ErrNotExist) {
		legacyData, legacyErr := os.ReadFile(legacyPath)
		if legacyErr != nil {
			if legacyConfigAbsent(legacyPath, legacyErr) {
				return nil, err // no config anywhere: a fresh install
			}
			// The old config is there but cannot be read (permissions). Saying
			// "no config" would start the Bridge empty, and the next save would
			// then leave the user's printers behind in the old location.
			return nil, legacyErr
		}
		data = legacyData
		err = nil
		fromLegacy = true
	}
	if err != nil {
		return nil, err
	}
	// restored: the config in memory came from a backup because config.json
	// would not parse, so it has to be written back to config.json.
	restored := false
	cfg, perr := ParseConfig(data)
	if perr != nil && !fromLegacy {
		if rc, ok := recoverFromBackups(preferredPath, perr); ok {
			cfg, perr, restored = rc, nil, true
		}
	}
	if perr != nil {
		// A corrupt preferred file with a good legacy one behind it: keep the
		// corrupt file as a backup and carry on from the legacy copy, which
		// the save below migrates back to the preferred path.
		legacyData, legacyErr := os.ReadFile(legacyPath)
		if legacyErr != nil || DataDirOverridden() || preferredPath == legacyPath {
			return nil, fmt.Errorf("%w: %v", ErrCorrupt, perr)
		}
		lcfg, lerr := ParseConfig(legacyData)
		if lerr != nil {
			return nil, fmt.Errorf("%w: %v", ErrCorrupt, perr)
		}
		backup, berr := backupFile(preferredPath)
		if berr != nil {
			return nil, fmt.Errorf("%w: %v", ErrCorrupt, perr)
		}
		log.Printf("ERROR: %s failed to load (%v); it was backed up to %s and the older config at %s is used instead", preferredPath, perr, backup, legacyPath)
		// Never silently: the legacy copy may be years old, so the dashboard
		// says which file the settings came from.
		legacyDate := time.Now()
		if fi, err := os.Stat(legacyPath); err == nil {
			legacyDate = fi.ModTime()
		}
		SetRecovered(&Recovery{From: legacyPath, Date: legacyDate, CorruptBackup: backup, Legacy: true})
		cfg = lcfg
		fromLegacy = true
	}
	if !fromLegacy && !restored {
		noteDowngrade(preferredPath, data, cfg)
	}

	backfilled := false
	for i := range cfg.Printers {
		if cfg.Printers[i].ID == "" {
			cfg.Printers[i].ID = NewPrinterID()
			backfilled = true
		}
	}

	// Write only when what is in memory differs from the preferred file: a
	// config moved over from the old location (best-effort migration, so future
	// updates keep using the stable user config path) or one whose printers
	// just got their IDs. Rewriting an unchanged file would drop every key this
	// build does not know, which costs the user their settings when an older
	// build opens a config a newer one wrote.
	// Two printers under one name collide everywhere a name is the key.
	renamed := dedupePrinterNames(cfg.Printers)

	if fromLegacy || restored || backfilled || renamed {
		err := SaveConfig(cfg)
		if err == nil && fromLegacy {
			retireLegacy(legacyPath, preferredPath)
		}
		if err != nil && renamed {
			log.Printf("WARNING: failed to save the renamed duplicate printers (%v); they are renamed again on the next start", err)
		}
		if err != nil && backfilled {
			log.Printf("WARNING: failed to persist backfilled printer IDs (%v); IDs will be regenerated on next restart until this config can be saved; printer identity will not be stable across restarts", err)
		}
	} else {
		// Not rewritten, so make sure a file an older build or the user left
		// readable by others is private: it holds access codes. Best effort.
		_ = os.Chmod(preferredPath, 0600)
	}

	return cfg, nil
}

// DataDirEnv names the environment variable that moves the data folder, the
// same as the --data-dir flag. It lets two Bridges run side by side.
const DataDirEnv = "FOXTRACK_BRIDGE_DATA_DIR"

var (
	dataDirMu       sync.RWMutex
	dataDirOverride string
)

// SetDataDir moves every data file (config, history, backups, logs) to dir.
// Called once at startup from the --data-dir flag; "" restores the default.
func SetDataDir(dir string) {
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			dir = abs
		}
	}
	dataDirMu.Lock()
	dataDirOverride = dir
	dataDirMu.Unlock()
}

// DataDirOverridden reports whether --data-dir or FOXTRACK_BRIDGE_DATA_DIR
// chose the folder. The legacy location next to the program is then never
// read: a second Bridge must not pick up the first one's old config.
func DataDirOverridden() bool {
	dataDirMu.RLock()
	set := dataDirOverride != ""
	dataDirMu.RUnlock()
	return set || strings.TrimSpace(os.Getenv(DataDirEnv)) != ""
}

// ConfigDir returns the directory where FoxTrack Bridge stores its data files.
// It is the only source of that folder: --data-dir (SetDataDir) first, then
// FOXTRACK_BRIDGE_DATA_DIR, then <user config dir>/FoxTrack-Bridge, then a
// config folder next to the program.
func ConfigDir() string {
	dataDirMu.RLock()
	override := dataDirOverride
	dataDirMu.RUnlock()
	if override != "" {
		return override
	}
	if env := strings.TrimSpace(os.Getenv(DataDirEnv)); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
		return env
	}
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		exe, _ := os.Executable()
		return filepath.Join(filepath.Dir(exe), "config")
	}
	return filepath.Join(base, "FoxTrack-Bridge")
}

var (
	// cloneGen hands out snapshot numbers. Callers clone while holding the
	// server's config lock, so a higher number always means a newer state.
	cloneGen atomic.Uint64

	// saveMu serializes SaveConfig. savedGen records, per file, the newest
	// snapshot written there.
	saveMu   sync.Mutex
	savedGen = map[string]uint64{}
)

// SaveConfig writes cfg to disk. Handlers clone the config under their lock
// and save after unlocking, so two saves can arrive in either order. A cloned
// snapshot older than the one already on disk is skipped: the newer snapshot
// was cloned later from the same live config, so it already holds every change
// the older one has. A config that did not come from Clone is always written.
func SaveConfig(cfg *Config) error {
	if cfg == nil {
		return errors.New("refusing to save a nil config")
	}
	p := configPath()
	saveMu.Lock()
	defer saveMu.Unlock()
	if cfg.gen != 0 && cfg.gen < savedGen[p] {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return err
	}
	out := *cfg
	if version.IsValid(version.AppVersion) || out.WrittenBy == "" {
		out.WrittenBy = version.AppVersion
	}
	data, err := json.MarshalIndent(&out, "", "  ")
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(p, data, 0600); err != nil {
		return err
	}
	if cfg.gen > savedGen[p] {
		savedGen[p] = cfg.gen
	}
	return nil
}

// WriteFileAtomic writes data to a temp file in the target directory and renames
// it over path, so a crash mid-write can never leave a truncated or partial file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename has succeeded
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameWithRetry(tmpName, path)
}

// Rename retry. On Windows an antivirus scanner or the search indexer can hold
// the file for a moment and the rename fails with an access error; trying
// again for about two seconds gets past it. Harmless elsewhere. The hooks are
// variables so a test can run it without waiting.
var (
	renameFile     = os.Rename
	renameSleep    = time.Sleep
	renameAttempts = 20
	renameWait     = 100 * time.Millisecond
)

func renameWithRetry(from, to string) error {
	var err error
	for i := 0; i < renameAttempts; i++ {
		if err = renameFile(from, to); err == nil {
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return err // a missing folder will not come back by waiting
		}
		if i < renameAttempts-1 {
			renameSleep(renameWait)
		}
	}
	return err
}

// BackupCorrupt moves a config file that failed to load aside as
// config.json.corrupt-<timestamp> so a fresh config can be saved without
// destroying the original. It checks the preferred path first, then the
// legacy path, and returns the backup location.
func BackupCorrupt() (string, error) {
	p := configPath()
	if _, err := os.Stat(p); err != nil {
		legacy := legacyConfigPath()
		if _, lerr := os.Stat(legacy); lerr != nil {
			return "", err
		}
		p = legacy
	}
	return backupFile(p)
}

// backupFile renames p to p.corrupt-<timestamp>, never over an existing backup.
func backupFile(p string) (string, error) {
	base := p + ".corrupt-" + time.Now().Format("20060102-150405")
	backup := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(backup); errors.Is(err, os.ErrNotExist) {
			break
		}
		backup = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(p, backup); err != nil {
		return "", err
	}
	return backup, nil
}
