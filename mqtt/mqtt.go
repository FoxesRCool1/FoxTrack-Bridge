package mqtt

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"foxtrack-bridge/capture"
	"foxtrack-bridge/history"
	"foxtrack-bridge/internal/logging"
	"foxtrack-bridge/pace"
	"foxtrack-bridge/webhook"
)

// flexInt unmarshals a JSON value that may arrive as either a number or a numeric string.
// BambuLab firmware sends cooling_fan_speed as an int in telemetry but as a string in
// upgrade_state messages, causing parse failures with a plain int field; AMS
// trays send tray_weight as a string. Anything that is not a number reads as 0
// rather than failing the whole report.
type flexInt int

func (f *flexInt) UnmarshalJSON(b []byte) error {
	var v any
	_ = json.Unmarshal(b, &v)
	n, _ := number(v)
	*f = flexInt(n)
	return nil
}

// setIf copies *src into dst when the field was present in the message.
func setIf(dst *string, src *string) {
	if src != nil {
		*dst = *src
	}
}

// number reads a decoded JSON number or numeric string ("1000", "98.5").
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

type Printer struct {
	Name            string
	IP              string
	Serial          string
	LANCode         string
	APIKey          string
	FoxTrack2APIKey string
	// Cloud: the config says this printer is reached over Bambu Cloud. Set
	// even while the cloud connection is down, when IsCloudSerial is false.
	Cloud bool
}

// AmsSlot holds the state of a single AMS filament tray.
type AmsSlot struct {
	Slot      int    `json:"slot"`                // 0-indexed tray position
	Color     string `json:"color"`               // 6-char hex, e.g. "FF0000"
	Material  string `json:"material"`            // e.g. "PLA", "PETG"
	Active    bool   `json:"active"`              // currently printing from this slot
	Remaining int    `json:"remaining,omitempty"` // 0-100% filament remaining; 0 means not reported or empty, -1 unknown (AMS)

	// Spool identity (Bambu); see webhook.RelayAmsSlot.
	TagUID        string `json:"tag_uid,omitempty"`
	TrayUUID      string `json:"tray_uuid,omitempty"`
	TraySubBrands string `json:"tray_sub_brands,omitempty"`
	TrayWeight    int    `json:"tray_weight,omitempty"`
	TrayInfoIdx   string `json:"tray_info_idx,omitempty"`
}

type TelemetryData struct {
	Status          string    `json:"status"`
	FileName        string    `json:"file_name"`
	Progress        int       `json:"progress"`
	Error           string    `json:"error"`
	PrinterID       string    `json:"printer_id"`
	Timestamp       int64     `json:"timestamp"`
	NozzleTemp      float64   `json:"nozzle_temp"`
	NozzleTarget    float64   `json:"nozzle_target"`
	BedTemp         float64   `json:"bed_temp"`
	BedTarget       float64   `json:"bed_target"`
	LightOn         bool      `json:"light_on"`
	TimeRemaining   int       `json:"time_remaining"`            // minutes
	SpeedLevel      int       `json:"speed_level"`               // 1=Silent 2=Standard 3=Sport 4=Ludicrous
	AMS             []AmsSlot `json:"ams,omitempty"`             // nil when no AMS
	ActiveExtruder  string    `json:"active_extruder,omitempty"` // non-default active extruder for multi-toolhead printers
	CoolingFanPct   int       `json:"cooling_fan_pct,omitempty"` // 0-100, absent when not reported
	FilamentUsedMM  float64   `json:"filament_used_mm,omitempty"`
	TotalPrintHours float64   `json:"total_print_hours,omitempty"` // lifetime hours: from printer for Bambu/Klipper, Bridge-tracked otherwise
	PrinterModel    string    `json:"printer_model,omitempty"`     // e.g. "X1 Carbon", "P1S", "Klipper"
	ExternalSpool   *AmsSlot  `json:"external_spool,omitempty"`    // Bambu vt_tray, Slot = ExternalSlot; nil until reported

	// ExternalSpool2 is the left (deputy) external spool of a dual-nozzle printer, Slot = ExternalSlot2; nil otherwise.
	ExternalSpool2 *AmsSlot `json:"external_spool_2,omitempty"`
	// Alarms is what the printer reports as wrong right now (Bambu HMS and
	// print_error, Klipper shutdowns, PrusaLink and OctoPrint error text).
	Alarms []webhook.RelayAlarm `json:"alarms,omitempty"`
	// Plug is the printer's smart plug, nil without one.
	Plug *webhook.RelayPlug `json:"plug,omitempty"`
	// ControlBlocked: the printer refused a control command (Bambu firmware
	// wants LAN Only Mode with Developer Mode on). Filled when the state is
	// read (GetPrinterState, GetPrintersState), never stored, and not part of
	// the FoxTrack relay payload, which is built field by field.
	ControlBlocked bool `json:"control_blocked,omitempty"`
}

type BambuReport struct {
	Print BambuPrint `json:"print"`
}

type BambuPrint struct {
	Msg                int      `json:"msg"`
	GcodeState         string   `json:"gcode_state"`
	SubTaskName        string   `json:"subtask_name"`
	McPercent          *int     `json:"mc_percent"` // pointers: nil when absent, 0 is a real value
	McPrintErrorCode   string   `json:"mc_print_error_code"`
	NozzleTemper       *float64 `json:"nozzle_temper"`
	NozzleTargetTemper *float64 `json:"nozzle_target_temper"`
	BedTemper          *float64 `json:"bed_temper"`
	BedTargetTemper    *float64 `json:"bed_target_temper"`
	Lights             []struct {
		Node string `json:"node"`
		Mode string `json:"mode"`
	} `json:"lights_report"`
	McRemainingTime int      `json:"mc_remaining_time"`
	SpdLvl          int      `json:"spd_lvl"`
	AmsStatus       int      `json:"ams_status"`
	CoolingFanSpeed *flexInt `json:"cooling_fan_speed"` // raw 0-15 value; nil when field absent (incremental update), 0 when fan is off
	TotalRunTimeSec int64    `json:"total_run_time"`    // lifetime seconds on the printer; only present in pushall responses
	MachineType     string   `json:"machine_type"`      // model identifier, e.g. "X1C", "P1S"; only present in pushall responses
	Ams             *struct {
		AMS []struct {
			ID   json.RawMessage `json:"id"` // raw AMS unit id: "0".."3", "128".. for an AMS HT (raw so an odd type never fails the message)
			Tray []struct {
				ID            string   `json:"id"`
				Color         *string  `json:"tray_color"` // 8-char RRGGBBAA
				Material      *string  `json:"tray_type"`
				Remain        *flexInt `json:"remain"`      // 0-100%, -1 when the printer does not know
				Weight        *flexInt `json:"tray_weight"` // grams, a string on current firmware
				TagUID        *string  `json:"tag_uid"`
				TrayUUID      *string  `json:"tray_uuid"`
				TraySubBrands *string  `json:"tray_sub_brands"`
				TrayInfoIdx   *string  `json:"tray_info_idx"`
			} `json:"tray"`
		} `json:"ams"`
		TrayNow string `json:"tray_now"` // currently loaded tray ("0"-"3"), "255" = none/external
	} `json:"ams"`
}

var (
	printerStates  = make(map[string]*TelemetryData)
	printerClients = make(map[string]mqtt.Client) // for sending control commands
	stateMutex     sync.RWMutex
	clientMutex    sync.RWMutex
	sequenceID     uint64
	sequenceMu     sync.Mutex

	// managedPrinters tracks the active connection goroutine per printer name.
	// Prevents duplicate goroutines when ConnectPrinter is called redundantly
	// and lets DisconnectPrinter stop a goroutine and wait for it to exit.
	managedPrinters   = make(map[string]*managedConn)
	managedPrintersMu sync.Mutex

	// snapshot throttle: last capture time and in-flight guard per printer.
	// snapFailures counts capture failures in a row and snapRetryAfter holds
	// the unix time before which no capture is tried; both use snapLastTMu.
	snapLastT      = make(map[string]int64)
	snapFailures   = make(map[string]int)
	snapRetryAfter = make(map[string]int64)
	snapLastTMu    sync.Mutex
	snapInFlight   = make(map[string]bool)
	snapInFlightMu sync.Mutex

	// relay webhook pacing: unix time of the last relay send per printer, and
	// whether a change is still waiting to be sent (pace.Decide). All three
	// maps are guarded by webhookLastSentMu.
	// webhookNoKeyLogged marks printers already told they have no API key,
	// so that line is logged once and not on every send.
	webhookLastSent    = make(map[string]int64)
	webhookHeld        = make(map[string]bool)
	webhookNoKeyLogged = make(map[string]bool)
	// offlineSent marks a printer FoxTrack was told is unreachable (see
	// reportOffline); the first real report clears it. Guarded by webhookLastSentMu.
	offlineSent = make(map[string]bool)
	// lastRelaySent is each printer's last real report, so the OFFLINE one
	// keeps its progress, file and spools. Guarded by webhookLastSentMu.
	lastRelaySent     = make(map[string]webhook.RelayPayload)
	webhookLastSentMu sync.Mutex

	// Relay posts leave on goroutines, so each waits for the printer's previous
	// post (relayTurn) and FoxTrack, which replaces status per post, never sees
	// an older snapshot after a newer one. A non-terminal post that a newer one
	// has queued behind is skipped (relaySeq): the newer is a full snapshot too.
	relayTurn    = make(map[string]chan struct{})
	relaySeq     = make(map[string]uint64)
	relayOrderMu sync.Mutex

	// sendRelay and sendHistory post to FoxTrack. Variables so tests can capture payloads.
	sendRelay   = webhook.SendRelay
	sendHistory = webhook.SendHistory
)

// A Bambu camera snapshot is taken at most every pace.SnapshotGap seconds while
// printing (snapInterval, 25 s, until FoxTrack says whether anyone is watching).
// After snapFailLimit failures in a row the printer is left alone for
// snapFailBackoff seconds: the X1 and H2 series do not serve the port 6000
// stream, so without a pause they log an error every 25 seconds all print long.
const (
	snapInterval    = pace.SnapshotGapLegacySec
	snapFailLimit   = 3
	snapFailBackoff = 10 * 60
)

// managedConn is the cancellation handle for one printer's management goroutine,
// mirroring lan.Controller's cancelers. stop is closed to ask the goroutine to
// shut down; done is closed by the goroutine once it has fully exited, so
// DisconnectPrinter can block until no old goroutine can race a reconnect.
type managedConn struct {
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func nextSequenceID() string {
	sequenceMu.Lock()
	defer sequenceMu.Unlock()
	sequenceID++
	return fmt.Sprintf("%d", sequenceID)
}

type printSession struct {
	StartTime   int64
	FileName    string
	NozzleTemp  float64
	BedTemp     float64
	TempSamples []history.TempSample
	lastSampleT int64     // unix time of last temp sample
	lastSeen    int64     // unix time of the last report during the print
	lastPercent int       // progress in the last report during the print
	Spools      []AmsSlot // every slot at the start, paired with the end for filament use
}

// sessionResumeGrace is how long a print may go unseen (a dropped MQTT
// connection) and still carry on in its session when it is seen again.
// The file name is the only check, so a reprint of the same file
// within this window joins the old session.
const sessionResumeGrace = 10 * 60

// resumes reports whether the print seen after a reconnect is the one s tracks.
func (s *printSession) resumes(fileName string, now int64) bool {
	return s != nil && fileName != "" && s.FileName == fileName && now-s.lastSeen <= sessionResumeGrace
}

// InPrint reports whether status belongs to a running print. A pause is part
// of the print, not its end.
func InPrint(status string) bool {
	return status == "printing" || status == "paused"
}

// Settled reports a status in which nothing moves or heats on its own: idle,
// or a print that ended. The safety guards (plug off, home) go by this, not by
// InPrint, so a status they do not know (Bambu PREPARE or SLICING while a
// print starts, a word from Home Assistant) counts as busy.
func Settled(status string) bool {
	switch status {
	case "idle", "finished", "error", "cancelled":
		return true
	}
	return false
}

var (
	activeSessions = make(map[string]*printSession)
	sessionMu      sync.Mutex
	// sweptSessions: printers whose saved session was checked once this run
	// (see makeHandler). movedSessions: printers whose session RenameSession
	// moved and whose RemovePrinterState has not run yet. Both guarded by
	// sessionMu.
	sweptSessions = make(map[string]bool)
	movedSessions = make(map[string]bool)
)

// copyTelemetry returns a deep copy of s so callers never hold live pointers
// into the state map, which is mutated concurrently by MQTT handlers.
func copyTelemetry(s *TelemetryData) *TelemetryData {
	c := *s
	if s.AMS != nil {
		c.AMS = append([]AmsSlot(nil), s.AMS...)
	}
	if s.ExternalSpool != nil {
		ext := *s.ExternalSpool
		c.ExternalSpool = &ext
	}
	if s.ExternalSpool2 != nil {
		ext2 := *s.ExternalSpool2
		c.ExternalSpool2 = &ext2
	}
	if s.Alarms != nil {
		c.Alarms = append([]webhook.RelayAlarm(nil), s.Alarms...)
	}
	if s.Plug != nil {
		pl := *s.Plug
		c.Plug = &pl
	}
	return &c
}

func GetPrinterState(name string) *TelemetryData {
	stateMutex.RLock()
	defer stateMutex.RUnlock()
	if s, ok := printerStates[name]; ok {
		c := copyTelemetry(s)
		c.ControlBlocked = c.Status != "disconnected" && ControlBlocked(name)
		return c
	}
	return &TelemetryData{Status: "disconnected", PrinterID: name}
}

func UpdatePrinterState(name string, t TelemetryData) {
	stateMutex.Lock()
	defer stateMutex.Unlock()
	if removedPrinters[name] {
		return // removed: a late write must not bring the printer back
	}
	t.PrinterID = name
	t.Timestamp = time.Now().Unix()
	printerStates[name] = &t
}

func GetPrintersState() map[string]*TelemetryData {
	stateMutex.RLock()
	defer stateMutex.RUnlock()
	out := make(map[string]*TelemetryData, len(printerStates))
	for k, v := range printerStates {
		out[k] = copyTelemetry(v)
		out[k].ControlBlocked = v.Status != "disconnected" && ControlBlocked(k)
	}
	return out
}

// SendCommandWithArgs sends a command with optional arguments.
// set_filament takes slot, material and color (see SetFilament).
// For start prints, accepted args are:
// - file_name or file: printer-local path or URL
// - url: explicit URL
// - start_command: optional override for printer command name (default: project_file)
func SendCommandWithArgs(printerName, command string, args map[string]interface{}) error {
	clientMutex.RLock()
	client, ok := printerClients[printerName]
	clientMutex.RUnlock()

	if !ok {
		return fmt.Errorf("printer %q is not connected (no active MQTT session)", printerName)
	}
	if !client.IsConnected() {
		return fmt.Errorf("printer %q MQTT session dropped; reconnecting, try again in a moment", printerName)
	}

	// Find serial for the topic
	// Copy what is needed under the lock: applyLightResult writes LightOn.
	stateMutex.RLock()
	lightWasOn := false
	if state, ok := printerStates[printerName]; ok {
		lightWasOn = state.LightOn
	}
	stateMutex.RUnlock()

	// We store serial in PrinterID only if set, so look it up from connected printer map
	serial := getSerial(printerName)
	if serial == "" {
		return fmt.Errorf("serial not found for %q", printerName)
	}

	// Over Bambu Cloud, current firmware rejects every command except the
	// light as unverified. Refuse early so the printer never sees them.
	cloud := IsCloudSerial(serial)
	if cloud && !cloudCommandAllowed(command) {
		return fmt.Errorf("%q is not available over Bambu Cloud: only the light can be controlled; switch the printer to LAN mode for full control", command)
	}

	topic := fmt.Sprintf("device/%s/request", serial)
	var payload string

	// ledPayload builds the ledctrl JSON for a single node with a fresh sequence_id.
	ledPayload := func(node, mode string) string {
		b, _ := json.Marshal(map[string]interface{}{
			"system": map[string]interface{}{
				"sequence_id":   nextSequenceID(),
				"command":       "ledctrl",
				"led_node":      node,
				"led_mode":      mode,
				"led_on_time":   500,
				"led_off_time":  500,
				"loop_times":    0,
				"interval_time": 0,
			},
		})
		return string(b)
	}

	// sendLights publishes ledctrl to both chamber_light and chamber_light2.
	// QoS 0: BambuLab's embedded broker does not reliably PUBACK QoS-1 publishes
	// on the request topic, so QoS 1 always times out. Fire-and-forget is safe on LAN.
	sendLights := func(mode string) {
		for _, node := range []string{"chamber_light", "chamber_light2"} {
			client.Publish(topic, 0, false, ledPayload(node, mode))
		}
	}

	// applyLightResult applies optimistic state and requests a fresh pushall.
	applyLightResult := func(wantOn bool) {
		stateMutex.Lock()
		if s, ok := printerStates[printerName]; ok {
			s.LightOn = wantOn
		}
		stateMutex.Unlock()
		if cloud {
			go cloudRequestPushall(serial) // rate-limited: at most one per minute per printer
		} else {
			go sendPushall(client, printerName, topic)
		}
	}

	switch command {
	case "pause":
		payload = `{"print":{"sequence_id":"0","command":"pause"}}`
	case "resume":
		payload = `{"print":{"sequence_id":"0","command":"resume"}}`
	case "stop":
		payload = `{"print":{"sequence_id":"0","command":"stop"}}`

	case "light_on":
		sendLights("on")
		log.Printf("[%s] sent command: light_on", printerName)
		applyLightResult(true)
		return nil

	case "light_off":
		sendLights("off")
		log.Printf("[%s] sent command: light_off", printerName)
		applyLightResult(false)
		return nil

	case "light":
		on := getBoolArg(args, "on")
		if on == nil {
			onVal := !lightWasOn
			on = &onVal
		}
		mode := "off"
		if *on {
			mode = "on"
		}
		sendLights(mode)
		log.Printf("[%s] sent command: light (%s)", printerName, mode)
		applyLightResult(*on)
		return nil

	case "toggle_light":
		wantOn := !lightWasOn
		mode := "off"
		if wantOn {
			mode = "on"
		}
		sendLights(mode)
		log.Printf("[%s] sent command: toggle_light (%s)", printerName, mode)
		applyLightResult(wantOn)
		return nil

	case "print_speed":
		level := getStringArg(args, "level")
		if level == "" {
			level = "2"
		}
		b, err := json.Marshal(map[string]interface{}{
			"print": map[string]interface{}{
				"sequence_id": "0",
				"command":     "print_speed",
				"param":       level,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to build print_speed payload: %w", err)
		}
		payload = string(b)

	case "fan_speed":
		pct := 0
		if v, ok := args["pct"].(float64); ok {
			pct = int(v)
		}
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		s := pct * 255 / 100
		b, err := json.Marshal(map[string]interface{}{
			"print": map[string]interface{}{
				"sequence_id": "0",
				"command":     "gcode_line",
				"param":       fmt.Sprintf("M106 P1 S%d", s),
			},
		})
		if err != nil {
			return fmt.Errorf("failed to build fan_speed payload: %w", err)
		}
		payload = string(b)

	case "gcode":
		line := getStringArg(args, "line")
		if line == "" {
			return fmt.Errorf("gcode command requires args[\"line\"]")
		}
		b, err := json.Marshal(map[string]interface{}{
			"print": map[string]interface{}{
				"sequence_id": "0",
				"command":     "gcode_line",
				"param":       line,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to build gcode payload: %w", err)
		}
		payload = string(b)

	case "start":
		target := getStringArg(args, "url")
		if target == "" {
			target = getStringArg(args, "file_name")
		}
		if target == "" {
			target = getStringArg(args, "file")
		}
		if target == "" {
			return fmt.Errorf("start command requires one of: url, file_name, or file")
		}
		if !strings.Contains(target, "://") {
			target = "file:///" + strings.TrimPrefix(target, "/")
		}
		startCommand := getStringArg(args, "start_command")
		if startCommand == "" {
			startCommand = "project_file"
		}
		b, err := json.Marshal(map[string]interface{}{
			"print": map[string]interface{}{
				"sequence_id": "0",
				"command":     startCommand,
				"url":         target,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to build start payload: %w", err)
		}
		payload = string(b)

	case "ams_load":
		amsId, _ := strconv.Atoi(getStringArg(args, "ams"))
		trayId, _ := strconv.Atoi(getStringArg(args, "tray"))
		// Use actual nozzle temp so the printer knows whether it needs to heat up first.
		currTemp := 25
		if st := GetPrinterState(printerName); st != nil && st.NozzleTemp > 0 {
			currTemp = int(st.NozzleTemp)
		}
		b, err := json.Marshal(map[string]interface{}{
			"print": map[string]interface{}{
				"sequence_id": nextSequenceID(),
				"command":     "ams_change_filament",
				"tar_ams":     amsId,
				"tar_tray":    trayId,
				"curr_temp":   currTemp,
				"tar_temp":    220,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to build ams_load payload: %w", err)
		}
		payload = string(b)

	case "ams_unload":
		// "param" key is required: BambuLab broker silently drops the message without it.
		b, err := json.Marshal(map[string]interface{}{
			"print": map[string]interface{}{
				"sequence_id": nextSequenceID(),
				"command":     "ams_unload_filament",
				"param":       "",
			},
		})
		if err != nil {
			return fmt.Errorf("failed to build ams_unload payload: %w", err)
		}
		payload = string(b)

	case "set_filament":
		return setFilamentFromArgs(printerName, serial, args)

	case "set_nozzle_temp", "set_bed_temp", "home":
		// The console (Bridge 2.5.2): M104 / M140 / G28 as a gcode_line.
		b, err := consolePayload(command, args)
		if err != nil {
			return err
		}
		payload = b

	default:
		return fmt.Errorf("unknown command: %q", command)
	}

	// QoS 0: same reasoning as sendLights above; BambuLab broker drops QoS-1 PUBACKs.
	client.Publish(topic, 0, false, payload)
	log.Printf("[%s] sent command: %s", printerName, command)

	// After filament settings change, the printer won't broadcast an update automatically.
	// Send a pushall after a short delay so the UI reflects the new colors/material.
	if command == "ams_unload" || command == "ams_load" {
		go func() {
			time.Sleep(400 * time.Millisecond)
			sendPushall(client, printerName, topic)
		}()
	}

	return nil
}

func getStringArg(args map[string]interface{}, key string) string {
	if args == nil {
		return ""
	}
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func getBoolArg(args map[string]interface{}, key string) *bool {
	if args == nil {
		return nil
	}
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	b, ok := v.(bool)
	if !ok {
		return nil
	}
	return &b
}

// printerSerials maps name → serial for control commands
var (
	printerSerials = make(map[string]string)
	serialMutex    sync.RWMutex
)

func setSerial(name, serial string) {
	serialMutex.Lock()
	defer serialMutex.Unlock()
	printerSerials[name] = serial
}

func getSerial(name string) string {
	serialMutex.RLock()
	defer serialMutex.RUnlock()
	return printerSerials[name]
}

// DisconnectPrinter stops the management goroutine for the named printer and
// blocks until it has fully exited, so a subsequent ConnectPrinter call can
// start a fresh one (e.g. after IP/LAN code change) without racing the old
// goroutine's shutdown. No-op if the printer has no active goroutine.
func DisconnectPrinter(name string) {
	managedPrintersMu.Lock()
	mc := managedPrinters[name]
	managedPrintersMu.Unlock()
	if mc == nil {
		return
	}
	mc.stopOnce.Do(func() { close(mc.stop) })

	// Drop the current client so commands fail fast and the connect loop's
	// wait returns promptly instead of idling until the next keepalive.
	clientMutex.Lock()
	if c, ok := printerClients[name]; ok {
		c.Disconnect(250)
		delete(printerClients, name)
	}
	clientMutex.Unlock()

	<-mc.done
}

// RenameSession moves a print in progress to the printer's new name, so a
// rename mid-print still records the print. The saved session and the last
// report's baseline follow the printer to its new name. Call before
// RemovePrinterState(old).
func RenameSession(oldName, newName string) {
	sessionMu.Lock()
	if s, ok := activeSessions[oldName]; ok && oldName != newName {
		activeSessions[newName] = s
		delete(activeSessions, oldName)
	}
	if oldName != newName {
		// The saved copy is keyed by serial, so RemovePrinterState(oldName)
		// must leave it, even right after a restart with nothing in memory yet.
		movedSessions[oldName] = true
	}
	sessionMu.Unlock()

	webhookLastSentMu.Lock()
	if oldName != newName {
		if lp, ok := lastRelaySent[oldName]; ok {
			lastRelaySent[newName] = lp
			delete(lastRelaySent, oldName)
		}
	}
	webhookLastSentMu.Unlock()
}

// RemovePrinterState deletes all per-printer state this package keeps for the
// named printer: telemetry, serial mapping, snapshot throttle, webhook dedup,
// and any active print session. Call after DisconnectPrinter when the printer
// is being removed (not just restarted).
func RemovePrinterState(name string) {
	// Marked first, so nothing already under way writes between the mark and
	// the reset (see removedPrinters).
	stateMutex.Lock()
	removedPrinters[name] = true
	stateMutex.Unlock()
	resetPrinterState(name)
}

// resetPrinterState forgets everything kept for name.
func resetPrinterState(name string) {
	setUserCancel(name, false)
	clearFailHold(name)
	stateMutex.Lock()
	delete(printerStates, name)
	stateMutex.Unlock()

	serialMutex.Lock()
	serial := printerSerials[name]
	delete(printerSerials, name)
	serialMutex.Unlock()

	sessionMu.Lock()
	delete(activeSessions, name)
	moved := movedSessions[name]
	delete(movedSessions, name)
	delete(sweptSessions, name)
	sessionMu.Unlock()
	if serial != "" && !moved {
		// The saved session too, so a printer re-added later starts clean;
		// a session a rename just moved keeps its saved copy.
		forgetSession(Printer{Name: name, Serial: serial})
	}

	snapLastTMu.Lock()
	delete(snapLastT, name)
	delete(snapFailures, name)
	delete(snapRetryAfter, name)
	snapLastTMu.Unlock()

	snapInFlightMu.Lock()
	delete(snapInFlight, name)
	snapInFlightMu.Unlock()

	webhookLastSentMu.Lock()
	delete(webhookLastSent, name)
	delete(webhookHeld, name)
	delete(webhookNoKeyLogged, name)
	delete(offlineSent, name)
	delete(lastRelaySent, name)
	webhookLastSentMu.Unlock()

	relayOrderMu.Lock()
	delete(relayTurn, name)
	delete(relaySeq, name)
	relayOrderMu.Unlock()

	forgetPrintFileState(name)
}

func ConnectPrinter(p Printer) {
	revivePrinter(p.Name)
	setSerial(p.Name, p.Serial)

	// Guard against duplicate goroutines. If a management goroutine is already
	// running for this printer (e.g. syncPrinterConnections called redundantly on
	// settings save), do nothing: the existing goroutine handles reconnects.
	managedPrintersMu.Lock()
	for managedPrinters[p.Name] != nil {
		old := managedPrinters[p.Name]
		managedPrintersMu.Unlock()
		select {
		case <-old.stop:
			// The old connection is on its way out (DisconnectPrinter in
			// another goroutine): wait for it, then connect, or the printer
			// would be left with no connection at all.
			<-old.done
		default:
			return
		}
		managedPrintersMu.Lock()
	}
	mc := &managedConn{stop: make(chan struct{}), done: make(chan struct{})}
	managedPrinters[p.Name] = mc
	managedPrintersMu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[%s] MQTT connection goroutine panic: %v", p.Name, r)
			}
			managedPrintersMu.Lock()
			if managedPrinters[p.Name] == mc {
				delete(managedPrinters, p.Name)
			}
			managedPrintersMu.Unlock()
			close(mc.done)
		}()
		var lostAt time.Time // when this outage began
		for {
			err := connectAndListen(p, mc.stop)

			// Remove client immediately so commands fail fast rather than
			// hitting a disconnected client.
			clientMutex.Lock()
			delete(printerClients, p.Name)
			clientMutex.Unlock()

			// Stop requested: exit without touching state, so a replacement
			// goroutine (or the delete handler) sees no stale writes.
			select {
			case <-mc.stop:
				log.Printf("[%s] MQTT connection stopped", p.Name)
				return
			default:
			}

			if err != nil {
				// A printer that stays off retries every 5s; say so three times
				// a minute at most, then how many lines were held back.
				logLimited("[%s] disconnected: %v; retrying in 5s", p.Name, err)
			}

			// Always update status to disconnected right away so the UI
			// disables controls instead of showing stale "idle/printing" state.
			// Error says why in a plain sentence (the card shows it under Offline).
			if lostAt.IsZero() || GetPrinterState(p.Name).Status != "disconnected" {
				lostAt = time.Now() // a fresh outage, not another failed retry of one
			}
			UpdatePrinterState(p.Name, TelemetryData{
				Status:    "disconnected",
				PrinterID: p.Name,
				Timestamp: time.Now().Unix(),
				Error:     connectProblem(p.IP, err),
			})
			// The Bridge is up and this printer is not: tell FoxTrack once the
			// outage is more than a blip.
			if time.Since(lostAt) >= offlineGrace {
				reportOffline(p, time.Now().Unix())
			}

			select {
			case <-mc.stop:
				log.Printf("[%s] MQTT connection stopped", p.Name)
				return
			case <-time.After(5 * time.Second):
			}
		}
	}()
}

// connectAndListen runs one MQTT session for p. It returns when the connection
// drops or when stop is closed; on stop it disconnects cleanly and returns nil.
func connectAndListen(p Printer, stop <-chan struct{}) error {
	broker := fmt.Sprintf("ssl://%s:8883", p.IP)
	done := make(chan struct{})
	// The connection-lost handler runs on a paho goroutine with no recover, so a
	// second invocation closing done again would panic and take the whole bridge
	// down. The cloud session already guards its close this way (cloud.go).
	var once sync.Once

	opts := mqtt.NewClientOptions()
	opts.AddBroker(broker)
	opts.SetUsername("bblp")
	opts.SetPassword(p.LANCode)
	opts.SetClientID(fmt.Sprintf("foxtrack-%s-%d", p.Serial, time.Now().UnixNano()))
	opts.SetTLSConfig(&tls.Config{InsecureSkipVerify: true})
	opts.SetConnectTimeout(10 * time.Second)
	// X1C owners report the link dropping every few minutes: the printer can be
	// slow to answer a ping while it sends a big report, and a 5 s wait was too
	// tight. The pushall below goes out every 30 s and the printer reports all
	// the time, so a longer keepalive does not let a NAT entry go idle.
	opts.SetKeepAlive(30 * time.Second)
	opts.SetPingTimeout(10 * time.Second)
	// Say 3.1.1 outright. Left unset, paho retries a refused login as MQTT 3.1,
	// which hides a wrong access code behind a protocol error (probe.go does the same).
	opts.SetProtocolVersion(4)
	opts.SetAutoReconnect(false)
	opts.SetCleanSession(true)

	opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) {
		log.Printf("[%s] connection lost: %v", p.Name, err)
		once.Do(func() { close(done) })
	})

	client := mqtt.NewClient(opts)
	token := client.Connect()
	if token.WaitTimeout(15*time.Second) && token.Error() != nil {
		return token.Error()
	}
	if !client.IsConnected() {
		client.Disconnect(0) // clean up any paho background goroutines
		return fmt.Errorf("connect timed out")
	}
	log.Printf("[%s] MQTT connected", p.Name)

	// Store client for control commands
	clientMutex.Lock()
	printerClients[p.Name] = client
	clientMutex.Unlock()

	topic := fmt.Sprintf("device/%s/report", p.Serial)
	subToken := client.Subscribe(topic, 0, makeHandler(p))
	if !subToken.WaitTimeout(10 * time.Second) {
		client.Disconnect(250)
		return fmt.Errorf("subscribe to %s timed out", topic)
	}
	if err := subToken.Error(); err != nil {
		client.Disconnect(250)
		return err
	}
	if st, ok := subToken.(*mqtt.SubscribeToken); ok && st.Result()[topic] == 0x80 {
		client.Disconnect(250)
		return errBadSerial // the broker refused the subscription
	}
	log.Printf("[%s] subscribed to %s", p.Name, topic)
	subscribedAt := time.Now()
	clearControlBlocked(p.Name) // a new session: the printer may have been set up since

	UpdatePrinterState(p.Name, TelemetryData{
		Status:    "connected",
		PrinterID: p.Name,
		Timestamp: time.Now().Unix(),
	})

	requestTopic := fmt.Sprintf("device/%s/request", p.Serial)
	sendPushall(client, p.Name, requestTopic)

	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-stop:
				return
			case <-ticker.C:
				if client.IsConnected() {
					sendPushall(client, p.Name, requestTopic)
				}
			}
		}
	}()

	select {
	case <-done:
		client.Disconnect(250)
		// Hung up within seconds of login, before a single report: the sign of a
		// serial number the printer does not own.
		if time.Since(subscribedAt) < 15*time.Second && GetPrinterState(p.Name).Status == "connected" {
			return errBadSerial
		}
		return errConnectionLost
	case <-stop:
		client.Disconnect(250)
		return nil
	}
}

func sendPushall(client mqtt.Client, printerName, requestTopic string) {
	payload := `{"pushing": {"sequence_id": "0", "command": "pushall"}}`
	client.Publish(requestTopic, 0, false, payload)
	if logging.Debug() { // one per connect and per resync; chatty with many printers
		log.Printf("[%s] sent pushall", printerName)
	}
}

// ShouldSendWebhook reports whether curr differs from prev in any field the
// cloud relay cares about. Shared by the Bambu MQTT path and the Klipper LAN
// path (lan.Controller) so both printer types deduplicate webhooks the same way.
func ShouldSendWebhook(prev, curr *TelemetryData) bool {
	if prev == nil {
		return true
	}
	return prev.Status != curr.Status ||
		prev.FileName != curr.FileName ||
		prev.Progress != curr.Progress ||
		prev.Error != curr.Error ||
		int(prev.NozzleTemp) != int(curr.NozzleTemp) ||
		int(prev.BedTemp) != int(curr.BedTemp) ||
		prev.LightOn != curr.LightOn ||
		prev.TimeRemaining != curr.TimeRemaining
}

// UrgentChange reports whether curr differs from prev in a field FoxTrack must
// see at once: the first reading, or a change of status, file, error or light.
// Progress, temperatures and time left can wait for the next paced send
// (pace.Decide). Shared by the Bambu and Klipper paths like ShouldSendWebhook.
func UrgentChange(prev, curr *TelemetryData) bool {
	if prev == nil {
		return true
	}
	return prev.Status != curr.Status ||
		prev.FileName != curr.FileName ||
		prev.Error != curr.Error ||
		prev.LightOn != curr.LightOn ||
		filamentChanged(prev, curr) ||
		alarmsChanged(prev.Alarms, curr.Alarms) ||
		plugChanged(prev.Plug, curr.Plug)
}

// Plug state and print energy come from the plug package, which the server
// wires in at startup; the mqtt package stays free of that import.
var (
	plugState   = func(name string) *webhook.RelayPlug { return nil }
	printEnergy = func(name string) *float64 { return nil }
)

// SetPlugSource installs the smart plug lookups shared with the lan package.
func SetPlugSource(state func(name string) *webhook.RelayPlug, energy func(name string) *float64) {
	plugState, printEnergy = state, energy
}

// PlugState is the installed plug lookup, for the lan package.
func PlugState(name string) *webhook.RelayPlug { return plugState(name) }

// PrintEnergy is the installed print energy lookup, for the lan package.
func PrintEnergy(name string) *float64 { return printEnergy(name) }

// ErrSnapshotNeedsFFmpeg is what a snapshot source returns when the printer's
// camera is RTSP (X1, H2, P2S) and this computer has no ffmpeg. The loop
// pauses that printer's snapshots without contacting it.
var ErrSnapshotNeedsFFmpeg = errors.New("X1/H2/P2S snapshots need ffmpeg on this computer")

// snapshotSource takes one camera picture for FoxTrack. The server installs
// the real one at startup (it knows the RTSP camera and ffmpeg); the default
// reads the port-6000 stream of the A1 and P1.
var snapshotSource = defaultSnapshot

// SetSnapshotSource installs the camera snapshot function used for FoxTrack
// photos, the way SetPlugSource installs the plug lookups.
func SetSnapshotSource(fn func(ctx context.Context, p Printer) ([]byte, error)) {
	if fn == nil {
		fn = defaultSnapshot
	}
	snapshotSource = fn
}

// Snapshot takes one camera picture with the installed source.
func Snapshot(ctx context.Context, p Printer) ([]byte, error) { return snapshotSource(ctx, p) }

func defaultSnapshot(ctx context.Context, p Printer) ([]byte, error) {
	return capture.BambuFrame(p.IP, p.LANCode, p.Name)
}

// noFFmpegBackoff is how long a printer's snapshots pause when ffmpeg is
// missing: no connection to the printer is made meanwhile.
const noFFmpegBackoff = 10 * 60

var noFFmpegLogged sync.Map // printer name -> true once the missing ffmpeg was logged

func makeHandler(p Printer) mqtt.MessageHandler {
	// handle takes one report. holdOver marks the bare FAILED a hold kept
	// back (see failHoldWait), now due. Callers hold handlerLock(p.Name).
	var handle func(msg mqtt.Message, holdOver bool)
	handle = func(msg mqtt.Message, holdOver bool) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[%s] MQTT message handler panic (message dropped): %v", p.Name, r)
			}
		}()
		var report BambuReport
		if err := json.Unmarshal(msg.Payload(), &report); err != nil {
			log.Printf("[%s] MQTT parse error: %v | payload: %.120s", p.Name, err, msg.Payload())
			return
		}
		if printerRemoved(p.Name) {
			return // a late message for a printer that was removed
		}
		holding := failHeld(p.Name)
		if holdOver && !holding {
			return // the hold was settled while its timer fired
		}

		pr := report.Print
		noteReportedError(p.Name, msg.Payload(), pr.McPrintErrorCode)
		projectReply := noteCommandReply(p.Name, msg.Payload()) // logged in full there
		noteSkipFields(p.Name, msg.Payload())                   // gcode_file and s_obj, for skip objects

		// Ignore messages that carry no print or system data at all.
		// msg:1 is a wifi signal heartbeat: silent skip, expected every few seconds.
		vtTray, vtDeputy, hasVtTray := parseVtTray(msg.Payload())
		hasAlarmKeys := payloadHasAlarmKeys(msg.Payload())
		hasData := pr.GcodeState != "" || pr.NozzleTemper != nil || pr.BedTemper != nil || pr.NozzleTargetTemper != nil || pr.BedTargetTemper != nil || len(pr.Lights) > 0 || pr.Ams != nil || pr.SpdLvl != 0 || pr.McPercent != nil || pr.McRemainingTime != 0 || hasVtTray || hasAlarmKeys
		if !hasData {
			if pr.Msg != 1 && !projectReply && hasPrintObject(msg.Payload()) {
				log.Printf("[%s] MQTT skip (no usable data) | gcode=%q | payload: %.120s", p.Name, pr.GcodeState, msg.Payload())
			}
			return
		}

		if holding && !holdOver && pr.GcodeState != "" && pr.GcodeState != "FAILED" {
			// The printer moved on before the hold ran out: the held FAILED
			// had no code, so it ends the print as an error first.
			handle(heldFailed{}, true)
			holding = false
		}

		// Preserve previous state for fields absent in incremental updates.
		prev := GetPrinterState(p.Name)

		alarms := mergeAlarms(prev.Alarms, msg.Payload())

		status := prev.Status
		if pr.GcodeState != "" {
			status = mapGcodeState(pr.GcodeState)
		}
		// Bambu reports a print the user stopped as FAILED, with a print_error
		// that says so. It is a cancelled print, not a failed one. The printer
		// keeps saying FAILED until the next print, also after the code is
		// cleared and across a reconnect, so the cancel is remembered apart
		// from the state (userCancels) until the printer leaves FAILED or
		// reports a real error.
		// Deltas omit mc_print_error_code: keep the last one. "0" means no error.
		errCode := prev.Error
		if pr.McPrintErrorCode != "" {
			errCode = pr.McPrintErrorCode
		}
		if errCode == "0" {
			errCode = ""
		}
		cancelCode := false
		if v, err := strconv.ParseInt(errCode, 10, 64); err == nil && userCancelCode(v) {
			cancelCode = true
			errCode = "" // the user's own stop is not an error
		}
		sawCancel, sawRealError := printErrorKinds(alarms)
		if v, err := strconv.ParseInt(pr.McPrintErrorCode, 10, 64); err == nil && v != 0 && !userCancelCode(v) {
			sawRealError = true
		}
		hasCode := cancelCode || sawCancel || sawRealError || errCode != ""
		if holding && pr.GcodeState == "" && hasCode {
			status = "error" // the held FAILED, now with its code
		}
		switch {
		case pr.GcodeState != "" && pr.GcodeState != "FAILED", sawRealError:
			setUserCancel(p.Name, false)
		case status == "error" && (cancelCode || sawCancel):
			setUserCancel(p.Name, true)
		}
		if !holdOver && pr.GcodeState == "FAILED" && InPrint(prev.Status) && !hasCode && !userCancel(p.Name) {
			// FAILED with no error code yet: a user stop sends its code in a
			// message of its own, which can come after this one. Wait for it.
			if !holding {
				log.Printf("[%s] FAILED with no error code: waiting up to %s for one", p.Name, failHoldWait)
			}
			status = prev.Status
			startFailHold(p.Name, func() {
				lock := handlerLock(p.Name)
				lock.Lock()
				defer lock.Unlock()
				handle(heldFailed{}, true)
			})
		} else if pr.GcodeState != "" || status == "error" {
			clearFailHold(p.Name)
		}
		if status == "error" && userCancel(p.Name) {
			status = "cancelled"
		}

		// Preserve file name across partial updates: BambuLab omits subtask_name
		// in incremental messages even when a print is running.
		fileName := prev.FileName
		if pr.SubTaskName != "" {
			fileName = pr.SubTaskName
		}
		// Clear file name when the printer is not printing.
		if status != "printing" && status != "paused" {
			fileName = ""
		}

		// Preserve temps and progress when absent in partial updates. An
		// explicit 0 (target after cooldown, progress at print start) is real.
		nozzleTemp := prev.NozzleTemp
		if pr.NozzleTemper != nil {
			nozzleTemp = *pr.NozzleTemper
		}
		nozzleTarget := prev.NozzleTarget
		if pr.NozzleTargetTemper != nil {
			nozzleTarget = *pr.NozzleTargetTemper
		}
		bedTemp := prev.BedTemp
		if pr.BedTemper != nil {
			bedTemp = *pr.BedTemper
		}
		bedTarget := prev.BedTarget
		if pr.BedTargetTemper != nil {
			bedTarget = *pr.BedTargetTemper
		}
		progress := prev.Progress
		if pr.McPercent != nil {
			progress = *pr.McPercent
		}
		timeRemaining := prev.TimeRemaining
		if pr.McRemainingTime != 0 {
			timeRemaining = pr.McRemainingTime
		}
		// Clear transient print fields when the printer is no longer actively printing.
		if status != "printing" && status != "paused" {
			timeRemaining = 0
			progress = 0
		}

		// Parse light state; preserve previous value when lights_report is absent.
		// Printers report either "chamber_light" or "work_light" depending on model.
		lightOn := prev.LightOn
		if len(pr.Lights) > 0 {
			lightOn = false
			for _, l := range pr.Lights {
				if (l.Node == "chamber_light" || l.Node == "work_light") && l.Mode == "on" {
					lightOn = true
				}
			}
		}

		// Speed level: preserve previous when absent (spd_lvl==0 means not reported).
		speedLevel := prev.SpeedLevel
		if pr.SpdLvl != 0 {
			speedLevel = pr.SpdLvl
		}

		// AMS: parse slot data; preserve previous when ams field is absent.
		// A list in a report with gcode_state (pushall) is the full picture and
		// rebuilds the slots; otherwise it is a delta and merges into the
		// previous slots by unit id + tray id, fields it omits keep their value.
		amsSlots := prev.AMS
		if pr.Ams != nil {
			if len(pr.Ams.AMS) > 0 {
				var oldSlots []AmsSlot
				var trayRefs []trayRef
				if pr.GcodeState == "" {
					oldSlots = prev.AMS
					trayRefs = getTrayRefs(p.Name)
				}
				amsSlots = append([]AmsSlot(nil), oldSlots...)
				trayRefs = append([]trayRef(nil), trayRefs...)
				for amsIdx, unit := range pr.Ams.AMS {
					for i, tray := range unit.Tray {
						ref := newTrayRef(amsIdx*4+i, amsIdx, i, strings.Trim(string(unit.ID), `"`), tray.ID)
						if j := slices.IndexFunc(trayRefs, func(r trayRef) bool { return r.Unit == ref.Unit && r.Tray == ref.Tray }); j >= 0 {
							ref.Slot = trayRefs[j].Slot // a known tray keeps its slot, wherever the delta lists it
							trayRefs[j] = ref
						} else {
							trayRefs = append(trayRefs, ref)
						}
						k := slices.IndexFunc(amsSlots, func(s AmsSlot) bool { return s.Slot == ref.Slot })
						if k < 0 {
							amsSlots = append(amsSlots, AmsSlot{Slot: ref.Slot})
							k = len(amsSlots) - 1
						}
						sl := &amsSlots[k]
						if tray.Color != nil {
							sl.Color = *tray.Color
							if len(sl.Color) >= 6 {
								sl.Color = sl.Color[:6] // strip alpha channel
							}
						}
						setIf(&sl.Material, tray.Material)
						if tray.Remain != nil {
							sl.Remaining = int(*tray.Remain)
						}
						if tray.Weight != nil {
							sl.TrayWeight = int(*tray.Weight)
						}
						if tray.TagUID != nil {
							sl.TagUID = tagID(*tray.TagUID)
						}
						if tray.TrayUUID != nil {
							sl.TrayUUID = tagID(*tray.TrayUUID)
						}
						setIf(&sl.TraySubBrands, tray.TraySubBrands)
						setIf(&sl.TrayInfoIdx, tray.TrayInfoIdx)
					}
				}
				setTrayRefs(p.Name, trayRefs)
			}
			if pr.Ams.TrayNow != "" {
				// tray_now reported (a full list or alone, e.g. at print start):
				// update Active on a copy rather than the previous state's slice.
				// Absent, the previous Active flags stay.
				trayNow := -1
				if n, err := strconv.Atoi(pr.Ams.TrayNow); err == nil && n < 254 {
					trayNow = n
				}
				amsSlots = append([]AmsSlot(nil), amsSlots...)
				for i := range amsSlots {
					amsSlots[i].Active = amsSlots[i].Slot == trayNow
				}
			}
		}

		trayNow := ""
		if pr.Ams != nil {
			trayNow = pr.Ams.TrayNow
		}
		extSpool := mergeExternalSpool(ExternalSlot, prev.ExternalSpool, vtTray, trayNow)
		extSpool2 := mergeExternalSpool(ExternalSlot2, prev.ExternalSpool2, vtDeputy, trayNow)

		// Cooling fan: raw 0-15 → 0-100%. Preserve previous when not reported (0).
		coolingFanPct := prev.CoolingFanPct
		if pr.CoolingFanSpeed != nil {
			coolingFanPct = int(*pr.CoolingFanSpeed) * 100 / 15
		}

		// Total lifetime print hours and model: only present in pushall responses;
		// preserve previous values so incremental updates don't zero them out.
		totalPrintHours := prev.TotalPrintHours
		if pr.TotalRunTimeSec > 0 {
			totalPrintHours = float64(pr.TotalRunTimeSec) / 3600
		}
		printerModel := prev.PrinterModel
		if pr.MachineType != "" {
			printerModel = mapMachineType(pr.MachineType)
		}

		t := TelemetryData{
			Status:          status,
			FileName:        fileName,
			Progress:        progress,
			Error:           errCode,
			NozzleTemp:      nozzleTemp,
			NozzleTarget:    nozzleTarget,
			BedTemp:         bedTemp,
			BedTarget:       bedTarget,
			LightOn:         lightOn,
			TimeRemaining:   timeRemaining,
			SpeedLevel:      speedLevel,
			AMS:             amsSlots,
			ExternalSpool:   extSpool,
			ExternalSpool2:  extSpool2,
			ActiveExtruder:  prev.ActiveExtruder,
			CoolingFanPct:   coolingFanPct,
			TotalPrintHours: totalPrintHours,
			PrinterModel:    printerModel,
			Alarms:          alarms,
			Plug:            plugState(p.Name),
		}

		// Track print sessions for history (including periodic temp samples).
		// After a reconnect (prev is the Bridge's own connected/disconnected
		// state) the same print carries on in its session, so its filament use
		// counts from the real start.
		sessionMu.Lock()
		sess := activeSessions[p.Name]
		firstLook := sess == nil // nothing in memory: the Bridge just started, or no print so far
		now := time.Now().Unix()
		if !sweptSessions[p.Name] && status != "connected" && status != "disconnected" {
			sweptSessions[p.Name] = true // the first real report of this run
			if sess == nil && Settled(status) {
				forgetSession(p) // the print ended while the Bridge was down; a reprint of the same file would adopt its saved copy
			}
		}
		reconnected := prev.Status == "connected" || prev.Status == "disconnected"
		if reconnected && InPrint(status) && sess != nil && !sess.resumes(fileName, now) {
			delete(activeSessions, p.Name) // a different print, or gone too long: start over
			sess = nil
		}
		if status == "printing" && (sess == nil || !InPrint(prev.Status) && !reconnected) {
			ns := &printSession{
				StartTime:   now,
				FileName:    fileName, // use merged value; pr.SubTaskName may be absent in the state-change message
				NozzleTemp:  nozzleTemp,
				BedTemp:     bedTemp,
				TempSamples: []history.TempSample{{T: 0, NozzleTemp: nozzleTemp, BedTemp: bedTemp}},
				lastSampleT: now,
				lastSeen:    now,
				lastPercent: progress,
				Spools:      spoolsAt(amsSlots, extSpool, extSpool2),
			}
			if firstLook {
				// The Bridge restarted in the middle of this print: take the
				// saved session back, so it keeps its real start and spools.
				ns.restoreIfSame(p, fileName, progress, now)
			}
			activeSessions[p.Name] = ns
			saveSession(p, ns)
			sessionMu.Unlock()
		} else if sess != nil && !InPrint(status) && status != "connected" && status != "disconnected" {
			// The print ended: seen live, or while the link was down (then the
			// first real report after the reconnect shows it).
			result := status
			if result != "finished" && result != "error" {
				result = "cancelled"
			}
			percentAtEnd := sess.lastPercent // progress is cleared in this report
			if result == "finished" {
				percentAtEnd = 100
			}
			filaments := pairFilaments(sess.Spools, spoolsAt(amsSlots, extSpool, extSpool2))
			rec := history.Record{
				PrinterName:  p.Name,
				FileName:     sess.FileName,
				NozzleTemp:   sess.NozzleTemp,
				BedTemp:      sess.BedTemp,
				StartTime:    sess.StartTime,
				EndTime:      now,
				Duration:     now - sess.StartTime,
				Result:       result,
				TempSamples:  sess.TempSamples,
				PercentAtEnd: percentAtEnd,
				Filaments:    historyFilaments(filaments),
			}
			delete(activeSessions, p.Name)
			forgetSession(p)
			sessionMu.Unlock()
			go func() {
				// printEnergy hands the reading over once, so take it here
				// for both the local record and FoxTrack.
				energy := printEnergy(p.Name)
				rec.EnergyWh = energy
				if err := history.Append(rec); err != nil {
					log.Printf("[%s] history write error: %v", p.Name, err)
				}
				if p.FoxTrack2APIKey != "" {
					sendHistory(p.FoxTrack2APIKey, webhook.HistoryURLV2, webhook.HistoryPayload{
						Type:         "print_complete",
						PrinterName:  p.Name,
						Serial:       p.Serial,
						FileName:     rec.FileName,
						NozzleTemp:   rec.NozzleTemp,
						BedTemp:      rec.BedTemp,
						StartTime:    time.Unix(rec.StartTime, 0).UTC().Format(time.RFC3339),
						EndTime:      time.Unix(rec.EndTime, 0).UTC().Format(time.RFC3339),
						Duration:     rec.Duration,
						Result:       rec.Result,
						Timestamp:    time.Now().UTC().Format(time.RFC3339),
						PercentAtEnd: percentAtEnd,
						Filaments:    filaments,
						EnergyWh:     energy,
					})
				}
			}()
		} else {
			if InPrint(status) && sess != nil {
				sess.lastSeen = now
				sess.lastPercent = progress
			}
			// Ongoing print: sample temps once per minute.
			if status == "printing" && sess != nil {
				changed := false
				if sess.FileName == "" && fileName != "" {
					sess.FileName = fileName
					changed = true
				}
				if now-sess.lastSampleT >= 60 {
					sess.TempSamples = append(sess.TempSamples, history.TempSample{
						T:          now - sess.StartTime,
						NozzleTemp: nozzleTemp,
						BedTemp:    bedTemp,
					})
					sess.lastSampleT = now
					changed = true
				}
				if changed { // about once a minute
					saveSession(p, sess)
				}
			}
			sessionMu.Unlock()
		}

		UpdatePrinterState(p.Name, t)

		// One line per report is about 1 a second per printer while printing.
		// By default log only what changed: state, file, the alarm set, and the
		// first report after a connect. FOXTRACK_BRIDGE_DEBUG=1 (or debug_log
		// in config.json) brings back every report.
		if reportLineWanted(prev.Status, status, prev.FileName, fileName, alarmsChanged(prev.Alarms, alarms), reconnected) {
			log.Printf("[%s] %s | %q | %d%% | nozzle:%.0f°C bed:%.0f°C",
				p.Name, status, fileName, progress,
				nozzleTemp, bedTemp)
		}

		// Pace relay webhooks. Bambu pushes ~1 message/second while printing.
		// Status, file, error and light changes (and print complete/failed) go
		// out at once; progress and temperatures follow at the pace FoxTrack
		// asked for (pace.Decide), with a heartbeat (pace.HeartbeatSec) so the website still
		// sees the printer as alive.
		terminal := status != prev.Status && (status == "finished" || status == "error" || status == "cancelled")
		relayNow := time.Now().Unix()
		// After a (re)connect the state restarts blank. Until a full report
		// (one with gcode_state) is merged the snapshot would be empty, and
		// FoxTrack replaces its stored status with each post: send nothing yet.
		sendWebhook, held := false, false
		if status != "connected" && status != "disconnected" {
			webhookLastSentMu.Lock()
			// The first real report after an OFFLINE post is urgent: FoxTrack
			// still shows the printer unreachable.
			wasOffline := offlineSent[p.Name]
			delete(offlineSent, p.Name)
			sendWebhook, held = pace.Decide(
				terminal || wasOffline || UrgentChange(prev, &t),
				ShouldSendWebhook(prev, &t),
				webhookHeld[p.Name],
				relayNow-webhookLastSent[p.Name],
				relayNow,
			)
			webhookHeld[p.Name] = held
			if sendWebhook {
				webhookLastSent[p.Name] = relayNow
			}
			webhookLastSentMu.Unlock()
		}

		if sendWebhook {
			queueRelay(p, terminal, func() webhook.RelayPayload {
				b := lightOn
				var relayAms []webhook.RelayAmsSlot
				for _, s := range amsSlots {
					relayAms = append(relayAms, relaySlot(s))
				}
				relayPayload := webhook.RelayPayload{
					Print: webhook.RelayPrint{
						// Not pr.GcodeState: most Bambu messages are partial and
						// leave it out. FoxTrack replaces the stored status with each
						// payload, so a blank state showed the printer as Unknown
						// until the next full report.
						GcodeState:         relayGcodeState(status),
						SubTaskName:        fileName,
						McPercent:          progress,
						NozzleTemper:       nozzleTemp,
						NozzleTargetTemper: nozzleTarget,
						BedTemper:          bedTemp,
						BedTargetTemper:    bedTarget,
						McRemainingTime:    RelayRemaining(status, timeRemaining),
						LightOn:            &b,
						Ams:                relayAms,
						ExternalSpool:      relayExternalSpool(extSpool),
						ExternalSpool2:     relayExternalSpool(extSpool2),
						Alarms:             webhook.CleanAlarms(t.Alarms), // a full report: [] means all clear
						Plug:               t.Plug,
					},
				}
				stampRelayIdentity(&relayPayload.Print, p, t.PrinterModel)
				return relayPayload
			})
		}

		// A cloud printer with no known IP has nothing to dial: no camera snapshot.
		if (t.Status == "printing" || t.Status == "paused") && p.FoxTrack2APIKey != "" && p.IP != "" {
			if snapshotDue(p.Name, time.Now().Unix()) {
				snapInFlightMu.Lock()
				busy := snapInFlight[p.Name]
				if !busy {
					snapInFlight[p.Name] = true
				}
				snapInFlightMu.Unlock()

				if !busy {
					serial := p.Serial
					snapPrinter := p
					name, apiKey := p.Name, p.FoxTrack2APIKey
					go func() {
						defer func() {
							snapInFlightMu.Lock()
							delete(snapInFlight, name)
							snapInFlightMu.Unlock()
						}()
						ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
						defer cancel()
						frame, err := snapshotSource(ctx, snapPrinter)
						if errors.Is(err, ErrSnapshotNeedsFFmpeg) {
							snapLastTMu.Lock()
							snapRetryAfter[name] = time.Now().Unix() + noFFmpegBackoff
							snapLastTMu.Unlock()
							if _, seen := noFFmpegLogged.LoadOrStore(name, true); !seen {
								log.Printf("[%s] %v; next try in %d minutes", name, err, noFFmpegBackoff/60)
							}
							return
						}
						if err != nil {
							if noteSnapshotFailure(name, time.Now().Unix()) {
								log.Printf("[%s] snapshot capture: %v; no picture after %d tries, next try in %d minutes", name, err, snapFailLimit, snapFailBackoff/60)
							} else {
								log.Printf("[%s] snapshot capture: %v", name, err)
							}
							return
						}
						noteSnapshotSuccess(name)
						if err := webhook.SendSnapshot(apiKey, webhook.SnapshotURLV2, serial, name, frame); err != nil {
							log.Printf("[%s] snapshot send: %v", name, err)
						}
					}()
				}
			}
		}
	}
	return func(_ mqtt.Client, msg mqtt.Message) {
		lock := handlerLock(p.Name)
		lock.Lock()
		defer lock.Unlock()
		handle(msg, false)
	}
}

// mapMachineType converts BambuLab internal model codes to human-readable names.
// If the value is already a recognisable string it is returned as-is.
func mapMachineType(t string) string {
	switch strings.ToUpper(strings.TrimSpace(t)) {
	case "X1C", "C11":
		return "X1 Carbon"
	case "X1E", "C12":
		return "X1E"
	case "X1", "C10":
		return "X1"
	case "P1P", "N1":
		return "P1P"
	case "P1S", "N2S", "N2":
		return "P1S"
	case "A1", "N4":
		return "A1"
	case "A1M", "A1MINI", "N4M":
		return "A1 Mini"
	case "H2D":
		return "H2D"
	default:
		return t // unknown code: pass through as-is
	}
}

func mapGcodeState(s string) string {
	switch s {
	case "IDLE":
		return "idle"
	case "RUNNING":
		return "printing"
	case "PAUSE":
		return "paused"
	case "FINISH":
		return "finished"
	case "FAILED":
		return "error"
	default:
		return s
	}
}

// relayGcodeState turns a Bridge status back into the Bambu gcode_state the
// FoxTrack relay expects. Raw Bambu states that mapGcodeState passes through
// (PREPARE, SLICING) go out unchanged. The Bridge's own connection states are
// not printer states, so they go out blank.
func relayGcodeState(status string) string {
	switch status {
	case "idle":
		return "IDLE"
	case "printing":
		return "RUNNING"
	case "paused":
		return "PAUSE"
	case "finished":
		return "FINISH"
	case "error":
		return "FAILED"
	case "cancelled":
		return "CANCELLED" // as PrusaLink and OctoPrint send it
	case "connected", "disconnected":
		return ""
	default:
		return status
	}
}

// RelayRemaining is the mc_remaining_time to send, in minutes. FoxTrack reads
// -1 as unknown (it used to guess 15 minutes for a missing field), so a print
// that is running with no estimate yet sends -1. Outside a print the value is
// as it is, 0 included.
func RelayRemaining(status string, minutes int) int {
	if InPrint(status) && minutes <= 0 {
		return -1
	}
	return minutes
}

// queueRelay posts one report for p off the caller's goroutine, to the current
// FoxTrack project first and the legacy one after it, so a dead legacy host
// never delays the current one. Each post waits for the printer's previous one
// (relayTurn), so FoxTrack, which replaces status per post, never sees an older
// snapshot after a newer one. A post a newer one has queued behind is skipped
// unless terminal. build runs on that goroutine, when it is the post's turn.
func queueRelay(p Printer, terminal bool, build func() webhook.RelayPayload) {
	if printerRemoved(p.Name) {
		return
	}
	send := sendRelay // read now, not in the goroutine: tests swap it
	relayOrderMu.Lock()
	relaySeq[p.Name]++
	mySeq, prevTurn, myTurn := relaySeq[p.Name], relayTurn[p.Name], make(chan struct{})
	relayTurn[p.Name] = myTurn
	relayOrderMu.Unlock()
	go func() {
		defer close(myTurn)
		if prevTurn != nil {
			<-prevTurn
		}
		relayOrderMu.Lock()
		superseded := relaySeq[p.Name] != mySeq
		relayOrderMu.Unlock()
		if superseded && !terminal {
			return
		}
		if printerRemoved(p.Name) {
			return // removed while this post waited its turn
		}
		if p.APIKey == "" && p.FoxTrack2APIKey == "" {
			webhookLastSentMu.Lock()
			logged := webhookNoKeyLogged[p.Name]
			webhookNoKeyLogged[p.Name] = true
			webhookLastSentMu.Unlock()
			if !logged {
				log.Printf("[%s] not sending to FoxTrack: no Bridge token set", p.Name)
			}
			return
		}
		payload := build()
		if payload.Print.GcodeState != "OFFLINE" {
			webhookLastSentMu.Lock()
			lastRelaySent[p.Name] = payload
			webhookLastSentMu.Unlock()
		}
		if p.FoxTrack2APIKey != "" {
			if err := send(p.FoxTrack2APIKey, webhook.RelayURLV2, p.Serial, p.Name, payload); err != nil {
				log.Printf("[%s] webhook error (v2): %v", p.Name, err)
			}
		}
		if p.APIKey != "" {
			if err := send(p.APIKey, webhook.URL, p.Serial, p.Name, payload); err != nil {
				log.Printf("[%s] webhook error (legacy): %v", p.Name, err)
			}
		}
	}()
}

// offlineGrace is how long a printer stays unreachable before FoxTrack is told.
// A Bambu link drops and returns within seconds now and then; that is not worth
// flipping the printer's status in FoxTrack and back.
const offlineGrace = 15 * time.Second

// reportOffline tells FoxTrack the Bridge is up but p is not reachable: an
// urgent post when the outage starts, and another every pace.HeartbeatSec
// while it lasts (the website treats a device it has not heard from for 90 s
// as unreachable, and a post that failed all its retries would otherwise
// never be resent), with gcode_state OFFLINE and nothing else the printer
// would have said (no alarms key, which means no change). The first real
// report afterwards is urgent too (see makeHandler). It counts as a status
// change for the pace: the printer's next send is measured from here.
func reportOffline(p Printer, now int64) {
	webhookLastSentMu.Lock()
	if offlineSent[p.Name] && now-webhookLastSent[p.Name] < pace.HeartbeatSec {
		webhookLastSentMu.Unlock()
		return
	}
	offlineSent[p.Name] = true
	webhookLastSent[p.Name] = now
	webhookHeld[p.Name] = false
	webhookLastSentMu.Unlock()
	queueRelay(p, true, func() webhook.RelayPayload { return offlineRelayPayload(p) })
}

func offlineRelayPayload(p Printer) webhook.RelayPayload {
	var last *webhook.RelayPayload
	webhookLastSentMu.Lock()
	if lp, ok := lastRelaySent[p.Name]; ok {
		last = &lp
	}
	webhookLastSentMu.Unlock()
	if last == nil { // after a restart: the saved print session still names the file and progress
		var sv savedSession
		if history.LoadSession(sessionKey(p), &sv) {
			last = &webhook.RelayPayload{Print: webhook.RelayPrint{SubTaskName: sv.FileName, McPercent: sv.LastPercent}}
		}
	}
	model := ""
	if last != nil {
		model = last.Print.PrinterModel
	}
	out := OfflinePayload(last, "bambu", model, plugState(p.Name))
	stampRelayIdentity(&out.Print, p, model)
	return out
}

// hasPrintObject reports whether an MQTT payload carries a "print" object.
// Some firmware also publishes messages without one, such as a bare {}. Those
// are not status reports, so they are not worth a log line.
func hasPrintObject(payload []byte) bool {
	var probe struct {
		Print json.RawMessage `json:"print"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return false
	}
	return len(probe.Print) > 0 && string(probe.Print) != "null"
}

// snapshotDue reports whether a camera snapshot should be taken for name at
// unix time now. When it returns true it also starts the next interval.
func snapshotDue(name string, now int64) bool {
	snapLastTMu.Lock()
	defer snapLastTMu.Unlock()
	if now-snapLastT[name] < pace.SnapshotGap(now) || now < snapRetryAfter[name] {
		return false
	}
	snapLastT[name] = now
	return true
}

// noteSnapshotFailure records a failed capture. It reports true when this
// failure starts a pause of snapFailBackoff seconds before the next try.
func noteSnapshotFailure(name string, now int64) bool {
	snapLastTMu.Lock()
	defer snapLastTMu.Unlock()
	snapFailures[name]++
	if snapFailures[name] < snapFailLimit {
		return false
	}
	snapRetryAfter[name] = now + snapFailBackoff
	return true
}

// noteSnapshotSuccess clears the failure count after a capture works.
func noteSnapshotSuccess(name string) {
	snapLastTMu.Lock()
	defer snapLastTMu.Unlock()
	delete(snapFailures, name)
	delete(snapRetryAfter, name)
}
