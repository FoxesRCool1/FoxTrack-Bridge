package mqtt

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"foxtrack-bridge/webhook"
)

// The shared alarm policy (BW4 in FoxTrack, BW5 here). The fixture is
// byte-identical in both repos: change it in both or in neither.
type severityFixture struct {
	PrintError struct {
		Rules []struct {
			Codes                 []string `json:"codes"`
			SecondGroupStartsWith string   `json:"second_group_starts_with"`
			Severity              string   `json:"severity"`
		} `json:"rules"`
		Default string `json:"default"`
	} `json:"print_error"`
	HMS struct {
		Levels  map[string]string `json:"levels"`
		Default string            `json:"default"`
	} `json:"hms"`
	Policy struct {
		AlertSeverities []string       `json:"alert_severities"`
		AlertAtOnce     []string       `json:"alert_at_once"`
		Wait            map[string]int `json:"wait_seconds_before_alert"`
	} `json:"policy"`
	Examples []struct {
		Source   string `json:"source"`
		Code     string `json:"code"`
		Severity string `json:"severity"`
	} `json:"examples"`
}

func loadFixture(t *testing.T) severityFixture {
	t.Helper()
	b, err := os.ReadFile("testdata/alarm_severity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f severityFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func hexVal(t *testing.T, s string) uint32 {
	t.Helper()
	v, err := strconv.ParseUint(strings.ReplaceAll(s, "_", ""), 16, 32)
	if err != nil {
		t.Fatal(err)
	}
	return uint32(v)
}

// severityOf runs one code through mergeAlarms, the way a report does.
func severityOf(t *testing.T, source, code string) string {
	t.Helper()
	var payload string
	switch source {
	case "print_error":
		payload = fmt.Sprintf(`{"print":{"print_error":%d}}`, hexVal(t, code))
	case "hms":
		v, err := strconv.ParseUint(strings.ReplaceAll(code, "_", ""), 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		payload = fmt.Sprintf(`{"print":{"hms":[{"attr":%d,"code":%d}]}}`, v>>32, v&0xFFFFFFFF)
	default:
		t.Fatalf("unknown source %q", source)
	}
	got := mergeAlarms(nil, []byte(payload))
	if len(got) != 1 || got[0].Code == nil || *got[0].Code != code {
		t.Fatalf("%s %s: merged to %+v", source, code, got)
	}
	return got[0].Severity
}

func TestAlarmSeverity_FixtureExamples(t *testing.T) {
	f := loadFixture(t)
	if len(f.Examples) == 0 {
		t.Fatal("no examples")
	}
	for _, e := range f.Examples {
		if got := severityOf(t, e.Source, e.Code); got != e.Severity {
			t.Errorf("%s %s = %s, want %s", e.Source, e.Code, got, e.Severity)
		}
	}
}

func TestAlarmSeverity_FixtureRules(t *testing.T) {
	f := loadFixture(t)
	for _, r := range f.PrintError.Rules {
		for _, c := range r.Codes {
			if got := severityOf(t, "print_error", c); got != r.Severity {
				t.Errorf("rule code %s = %s, want %s", c, got, r.Severity)
			}
		}
		if r.SecondGroupStartsWith != "" {
			// A code no earlier rule names: first digit of the second group
			// is the rule's, the rest is arbitrary.
			c := "0900_" + r.SecondGroupStartsWith + "123"
			if got := severityOf(t, "print_error", c); got != r.Severity {
				t.Errorf("second group %s* (%s) = %s, want %s", r.SecondGroupStartsWith, c, got, r.Severity)
			}
		}
	}
	// No rule matches: the default.
	if got := severityOf(t, "print_error", "0500_0001"); got != f.PrintError.Default {
		t.Errorf("default = %s, want %s", got, f.PrintError.Default)
	}
	for level, want := range f.HMS.Levels {
		code := "0300_1200_" + level + "_0001"
		if got := severityOf(t, "hms", code); got != want {
			t.Errorf("hms level %s = %s, want %s", level, got, want)
		}
	}
	if got := severityOf(t, "hms", "0300_1200_00FF_0001"); got != f.HMS.Default {
		t.Errorf("hms default = %s, want %s", got, f.HMS.Default)
	}
}

func TestAlarmSeverity_FixturePolicy(t *testing.T) {
	f := loadFixture(t)
	if strings.Join(f.Policy.AlertSeverities, ",") != "fatal,serious" || strings.Join(f.Policy.AlertAtOnce, ",") != "fatal" {
		t.Fatalf("policy changed: %+v", f.Policy)
	}
	if f.Policy.Wait["bridge"] != 90 {
		t.Fatalf("bridge wait = %d, the watcher uses 90 s", f.Policy.Wait["bridge"])
	}
}

// The codes the old table rang for that now stay quiet: print paused (8xxx)
// and notices (Cxxx). Spaghetti and runout still ring.
func TestAlarmSeverity_PausedCodesStopRinging(t *testing.T) {
	for code, want := range map[string]string{
		"0300_8001": webhook.AlarmInfo, "0300_8013": webhook.AlarmInfo,
		"0300_800F": webhook.AlarmCommon,
		"0300_8003": webhook.AlarmSerious, "0300_8004": webhook.AlarmSerious,
	} {
		if got := severityOf(t, "print_error", code); got != want {
			t.Errorf("%s = %s, want %s", code, got, want)
		}
	}
}

// A Wi-Fi drop must not read as an all-clear: the alarms stay across the
// disconnected state, and a report without hms or print_error keeps them.
func TestDisconnect_CarriesAlarmsAndDoesNotClear(t *testing.T) {
	name := "carry-test"
	t.Cleanup(func() {
		stateMutex.Lock()
		delete(printerStates, name)
		stateMutex.Unlock()
	})
	open := mergeAlarms(nil, []byte(`{"print":{"print_error":50348032}}`)) // 0x0300_4000
	if len(open) != 1 || open[0].Severity != webhook.AlarmSerious {
		t.Fatalf("setup: %+v", open)
	}
	UpdatePrinterState(name, TelemetryData{Status: "printing", Alarms: open})
	UpdatePrinterState(name, disconnectedTelemetry(name, "no route"))
	UpdatePrinterState(name, disconnectedTelemetry(name, "no route")) // a second failed retry
	// The reconnect itself: the "connected" state keeps them too.
	if d := GetPrinterState(name); d.Status != "disconnected" || len(d.Alarms) != 1 {
		t.Fatalf("disconnected state lost the alarm: %+v", d)
	}
	UpdatePrinterState(name, connectedTelemetry(name))
	d := GetPrinterState(name)
	if d.Status != "connected" || len(d.Alarms) != 1 {
		t.Fatalf("connected state lost the alarm: %+v", d)
	}
	// The first report back carries neither key: the list must stay.
	after := mergeAlarms(d.Alarms, []byte(`{"print":{"gcode_state":"RUNNING","mc_percent":40}}`))
	if len(after) != 1 || webhook.CleanAlarms(after) == nil || len(webhook.CleanAlarms(after)) != 1 {
		t.Fatalf("report without alarm keys cleared the list: %+v", after)
	}
	// The relay rule stays: an explicit empty hms list is the all-clear.
	if got := mergeAlarms(after, []byte(`{"print":{"print_error":0}}`)); len(got) != 0 {
		t.Fatalf("print_error 0 must clear: %+v", got)
	}
}
