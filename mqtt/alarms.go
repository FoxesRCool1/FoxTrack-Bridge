package mqtt

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"foxtrack-bridge/webhook"
)

// Bambu alarms come from two fields of the print report: the hms list
// ({attr, code} pairs) and print_error (one number). Both arrive only when
// they change, so the merged list lives in TelemetryData.Alarms and each
// report replaces only the part it carries.

// hmsEntry is one item of print.hms. attr and code are 32-bit values.
type hmsEntry struct {
	Attr uint32
	Code uint32
}

func (h *hmsEntry) UnmarshalJSON(b []byte) error {
	var raw struct {
		Attr any `json:"attr"`
		Code any `json:"code"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	a, _ := number(raw.Attr)
	c, _ := number(raw.Code)
	h.Attr, h.Code = uint32(int64(a)), uint32(int64(c))
	return nil
}

// HMSCode formats an HMS entry the way Bambu Studio and the Bambu wiki do:
// the 8 hex digits of attr, then the 8 of code, in groups of 4 joined by "_",
// e.g. 0300_1200_0002_0001.
func HMSCode(attr, code uint32) string {
	s := fmt.Sprintf("%08X%08X", attr, code)
	return s[0:4] + "_" + s[4:8] + "_" + s[8:12] + "_" + s[12:16]
}

// HMSSeverity reads the level Bambu Studio reads: bits 16-31 of code.
func HMSSeverity(code uint32) string {
	switch (code >> 16) & 0xFFFF {
	case 1:
		return webhook.AlarmFatal
	case 2:
		return webhook.AlarmSerious
	case 3:
		return webhook.AlarmCommon
	case 4:
		return webhook.AlarmInfo
	}
	return webhook.AlarmCommon
}

// PrintErrorCode formats print_error as Bambu shows it: XXXX_XXXX.
func PrintErrorCode(v int64) string {
	s := fmt.Sprintf("%08X", uint32(v))
	return s[0:4] + "_" + s[4:8]
}

// hmsAlarm turns one HMS entry into the alarm FoxTrack stores. message is
// Bambu's own text for the code (hms.go), or null for a code the table lacks;
// FoxTrack shows the code with a link to the Bambu wiki page either way.
func hmsAlarm(h hmsEntry) webhook.RelayAlarm {
	return webhook.CodeAlarm(webhook.AlarmSourceHMS, HMSCode(h.Attr, h.Code), HMSSeverity(h.Code), hmsText(h.Attr, h.Code))
}

// payloadHasAlarmKeys is the cheap check that decides whether a report can
// change the alarm list at all.
func payloadHasAlarmKeys(payload []byte) bool {
	s := string(payload)
	return strings.Contains(s, `"hms"`) || strings.Contains(s, `"print_error"`)
}

// mergeAlarms applies one report to the previous alarm list. A report with an
// hms key replaces every hms alarm (an empty list clears them); one with a
// print_error key replaces the print_error alarm (0 clears it). A report with
// neither keeps prev as it is.
func mergeAlarms(prev []webhook.RelayAlarm, payload []byte) []webhook.RelayAlarm {
	if !payloadHasAlarmKeys(payload) {
		return prev
	}
	var probe struct {
		Print struct {
			HMS        *[]hmsEntry `json:"hms"`
			PrintError *flexInt    `json:"print_error"`
		} `json:"print"`
	}
	if json.Unmarshal(payload, &probe) != nil {
		return prev
	}
	out := make([]webhook.RelayAlarm, 0, len(prev)+1)
	for _, a := range prev {
		if a.Source == webhook.AlarmSourceHMS && probe.Print.HMS != nil {
			continue
		}
		if a.Source == webhook.AlarmSourcePrintError && probe.Print.PrintError != nil {
			continue
		}
		out = append(out, a)
	}
	if probe.Print.PrintError != nil {
		if v := int64(*probe.Print.PrintError); v != 0 {
			out = append(out, webhook.CodeAlarm(webhook.AlarmSourcePrintError, PrintErrorCode(v), PrintErrorSeverity(v), printErrorText(v)))
		}
	}
	if probe.Print.HMS != nil {
		for _, h := range *probe.Print.HMS {
			if h.Attr == 0 && h.Code == 0 {
				continue
			}
			out = append(out, hmsAlarm(h))
		}
	}
	return out
}

// disconnectedTelemetry is the state of a printer whose link dropped. Its
// alarms carry over from the last state: the printer reports hms and
// print_error only when they change, so the first report after a reconnect
// usually has neither. Starting from an empty list would send [] (all clear)
// to FoxTrack and raise the alarm again later.
func disconnectedTelemetry(name, problem string) TelemetryData {
	return TelemetryData{
		Status:    "disconnected",
		PrinterID: name,
		Timestamp: time.Now().Unix(),
		Error:     problem,
		Alarms:    GetPrinterState(name).Alarms,
	}
}

// connectedTelemetry is the state between a new subscription and the first
// report. The alarms are not wiped: that report may carry no hms or
// print_error key, and an empty list would read as an all-clear.
func connectedTelemetry(name string) TelemetryData {
	return TelemetryData{
		Status:    "connected",
		PrinterID: name,
		Timestamp: time.Now().Unix(),
		Alarms:    GetPrinterState(name).Alarms,
	}
}

// PrintErrorSeverity is the shared severity table for print_error codes
// (testdata/alarm_severity.json, identical to FoxTrack's copy). The first
// rule that matches wins:
//
//	0300_400C, 0500_400E  info     the user canceled the task
//	0300_8001, 0300_8013  info     paused by the user, or a pause in the file
//	0300_8003, 0300_8004  serious  spaghetti, filament runout: waits for a person
//	XXXX_4XXX             serious  the job stopped
//	XXXX_8XXX             common   print paused, needs attention
//	XXXX_CXXX             info     a prompt or notice
//	anything else         serious
func PrintErrorSeverity(v int64) string {
	switch uint32(v) {
	case 0x0300400C, 0x0500400E, 0x03008001, 0x03008013:
		return webhook.AlarmInfo
	case 0x03008003, 0x03008004:
		return webhook.AlarmSerious
	}
	switch (uint32(v) >> 12) & 0xF {
	case 0x4:
		return webhook.AlarmSerious
	case 0x8:
		return webhook.AlarmCommon
	case 0xC:
		return webhook.AlarmInfo
	}
	return webhook.AlarmSerious
}

// userCancelCode reports a print_error that means the user stopped the print:
// 0300_400C "The task was canceled." and 0500_400E "Job was cancelled.". The
// printer sends it with gcode_state FAILED.
func userCancelCode(v int64) bool {
	return v == 0x0300400C || v == 0x0500400E
}

// printErrorKinds reads the print_error alarm of an alarm list: cancel when
// it is a user-cancel code, real when it is any other code.
func printErrorKinds(alarms []webhook.RelayAlarm) (cancel, real bool) {
	for _, a := range alarms {
		if a.Source != webhook.AlarmSourcePrintError || a.Code == nil {
			continue
		}
		if c := *a.Code; c == PrintErrorCode(0x0300400C) || c == PrintErrorCode(0x0500400E) {
			cancel = true
		} else {
			real = true
		}
	}
	return cancel, real
}

// userCancels holds the printers whose last print ended by the user's own
// stop. It lives outside the telemetry, which a reconnect starts over.
var (
	userCancelMu sync.Mutex
	userCancels  = map[string]bool{}
)

func setUserCancel(name string, on bool) {
	userCancelMu.Lock()
	defer userCancelMu.Unlock()
	if on {
		userCancels[name] = true
	} else {
		delete(userCancels, name)
	}
}

func userCancel(name string) bool {
	userCancelMu.Lock()
	defer userCancelMu.Unlock()
	return userCancels[name]
}

// alarmsChanged reports whether two alarm lists differ in any item.
func alarmsChanged(a, b []webhook.RelayAlarm) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i].Source != b[i].Source || a[i].Severity != b[i].Severity ||
			strPtr(a[i].Code) != strPtr(b[i].Code) || strPtr(a[i].Message) != strPtr(b[i].Message) {
			return true
		}
	}
	return false
}

func strPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// plugChanged reports a change FoxTrack must see at once: the plug came,
// went, switched, or stopped answering.
func plugChanged(a, b *webhook.RelayPlug) bool {
	if (a == nil) != (b == nil) {
		return true
	}
	return a != nil && (a.On != b.On || a.Reachable != b.Reachable)
}
