package main

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/events"
	mqttpkg "foxtrack-bridge/mqtt"
	"foxtrack-bridge/webhook"
)

func alarmOf(code, sev string) webhook.RelayAlarm {
	c, m := code, "text "+code
	return webhook.RelayAlarm{Source: "hms", Code: &c, Message: &m, Severity: sev}
}

// policyStepper walks one printer through diffState.
func policyStepper(t *testing.T, base time.Time) (step func(status string, at time.Duration, as ...webhook.RelayAlarm) []events.Event) {
	t.Helper()
	watchMu.Lock()
	t.Cleanup(watchMu.Unlock)
	watched = map[string]*watchState{}
	p := config.Printer{ID: "p1", Name: "Fox"}
	step = func(status string, at time.Duration, as ...webhook.RelayAlarm) []events.Event {
		return diffState(p, &mqttpkg.TelemetryData{Status: status, FileName: "cube.3mf", Alarms: as}, base.Add(at))
	}
	step("printing", 0) // seed, mid-print
	return step
}

// The shared fixture and the watcher agree on the wait.
func TestAlarmPolicy_WaitMatchesFixture(t *testing.T) {
	b, err := os.ReadFile("../../mqtt/testdata/alarm_severity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Policy struct {
			Wait map[string]int `json:"wait_seconds_before_alert"`
		} `json:"policy"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(f.Policy.Wait["bridge"]) * time.Second; got != alarmWaitBeforeAlert {
		t.Fatalf("fixture says %v, watcher waits %v", got, alarmWaitBeforeAlert)
	}
}

func TestAlarmPolicy_SeriousRingsOnlyAfterWait(t *testing.T) {
	step := policyStepper(t, time.Unix(3_000_000, 0))
	s := alarmOf("S", "serious")
	if es := step("printing", 3*time.Second, s); es != nil {
		t.Fatalf("serious alarm rang at once: %+v", es)
	}
	if es := step("printing", alarmWaitBeforeAlert, s); es != nil {
		t.Fatalf("rang before the wait was over: %+v", es)
	}
	es := step("printing", 3*time.Second+alarmWaitBeforeAlert, s)
	if len(es) != 1 || es[0].Kind != events.PrinterError || es[0].Alarms[0].Code != "S" {
		t.Fatalf("still there after the wait: want one PrinterError, got %+v", es)
	}
	if es := step("printing", 10*time.Minute, s); es != nil {
		t.Fatalf("rang twice for one failure: %+v", es)
	}
}

func TestAlarmPolicy_GoneBeforeWaitSendsNothing(t *testing.T) {
	step := policyStepper(t, time.Unix(3_100_000, 0))
	s := alarmOf("S", "serious")
	step("printing", 3*time.Second, s)
	if es := step("printing", 60*time.Second); es != nil {
		t.Fatalf("gone before the wait: %+v", es)
	}
	// Not even an all-clear, long after.
	for _, at := range []time.Duration{2 * time.Minute, 5 * time.Minute, time.Hour} {
		if es := step("printing", at); es != nil {
			t.Fatalf("at %v: %+v", at, es)
		}
	}
	// A flicker restarts the wait: back at 100 s does not ring until 90 s later.
	step("printing", 100*time.Second, s)
	if es := step("printing", 100*time.Second+alarmWaitBeforeAlert-time.Second, s); es != nil {
		t.Fatalf("wait did not restart: %+v", es)
	}
}

func TestAlarmPolicy_FatalRingsAtOnce(t *testing.T) {
	step := policyStepper(t, time.Unix(3_200_000, 0))
	es := step("printing", 3*time.Second, alarmOf("F", "fatal"), alarmOf("S", "serious"))
	if len(es) != 1 || es[0].Kind != events.PrinterError || len(es[0].Alarms) != 1 || es[0].Alarms[0].Code != "F" {
		t.Fatalf("fatal must ring alone and at once: %+v", es)
	}
	es = step("printing", 3*time.Second+alarmWaitBeforeAlert, alarmOf("F", "fatal"), alarmOf("S", "serious"))
	if len(es) != 1 || es[0].Alarms[0].Code != "S" {
		t.Fatalf("serious rings after its wait: %+v", es)
	}
}

func TestAlarmPolicy_CommonAndInfoNeverRing(t *testing.T) {
	step := policyStepper(t, time.Unix(3_300_000, 0))
	for _, at := range []time.Duration{3 * time.Second, time.Minute, 10 * time.Minute, time.Hour} {
		if es := step("printing", at, alarmOf("C", "common"), alarmOf("I", "info")); es != nil {
			t.Fatalf("at %v: %+v", at, es)
		}
	}
}

// A ringing alarm that goes away still gets its all-clear.
func TestAlarmPolicy_RungAlarmStillClears(t *testing.T) {
	step := policyStepper(t, time.Unix(3_400_000, 0))
	step("printing", 3*time.Second, alarmOf("F", "fatal"))
	step("printing", 10*time.Second)
	es := step("printing", 10*time.Second+alarmClearAfter)
	if len(es) != 1 || es[0].Kind != events.PrinterAlarmCleared {
		t.Fatalf("want one all-clear, got %+v", es)
	}
}

// A pause with a serious alarm in the same poll is one message.
func TestAlarmPolicy_PauseAndErrorAreOneMessage(t *testing.T) {
	step := policyStepper(t, time.Unix(3_500_000, 0))
	s := alarmOf("S", "serious")
	es := step("paused", 6*time.Second, s)
	if len(es) != 1 || es[0].Kind != events.PrintPaused || len(es[0].Alarms) != 1 || es[0].Alarms[0].Code != "S" {
		t.Fatalf("pause must carry the alarm and nothing else: %+v", es)
	}
	if es := step("paused", 6*time.Second+alarmWaitBeforeAlert+time.Second, s); es != nil {
		t.Fatalf("the alarm rang again after the pause message: %+v", es)
	}
	// What the pause message told still gets its all-clear when it ends.
	step("paused", 5*time.Minute)
	if es := step("paused", 5*time.Minute+alarmClearAfter); len(es) != 1 || es[0].Kind != events.PrinterAlarmCleared {
		t.Fatalf("want one all-clear: %+v", es)
	}
}

// A print that fails: the failed message takes the alarms, none rings after it.
func TestAlarmPolicy_FailedAndErrorAreOneMessage(t *testing.T) {
	watchMu.Lock()
	watched = map[string]*watchState{}
	watchMu.Unlock()
	p := config.Printer{ID: "p1", Name: "Fox"}
	t0 := time.Unix(3_600_000, 0)
	s := alarmOf("S", "serious")
	watchMu.Lock()
	diffState(p, &mqttpkg.TelemetryData{Status: "idle"}, t0)
	diffState(p, &mqttpkg.TelemetryData{Status: "printing"}, t0.Add(3*time.Second))
	watchMu.Unlock()

	// The history record comes first: the failed message carries the alarm.
	as := absorbForEnd("Fox", []webhook.RelayAlarm{s, alarmOf("C", "common")}, t0.Add(6*time.Second))
	if len(as) != 1 || as[0].Code != "S" {
		t.Fatalf("failed message alarms: %+v", as)
	}
	watchMu.Lock()
	defer watchMu.Unlock()
	for _, at := range []time.Duration{9 * time.Second, 9*time.Second + alarmWaitBeforeAlert, 5 * time.Minute} {
		if es := diffState(p, &mqttpkg.TelemetryData{Status: "error", Alarms: []webhook.RelayAlarm{s}}, t0.Add(at)); es != nil {
			t.Fatalf("at %v: second message for the same failure: %+v", at, es)
		}
	}
}

// A printer in error with no print behind it (no PrintFailed will come) still
// rings its serious alarm after the wait.
func TestAlarmPolicy_ErrorStatusWithoutPrintStillRings(t *testing.T) {
	step := policyStepper(t, time.Unix(3_700_000, 0))
	s := alarmOf("S", "serious")
	step("error", 6*time.Second, s)
	es := step("error", 6*time.Second+alarmWaitBeforeAlert, s)
	if len(es) != 1 || es[0].Kind != events.PrinterError {
		t.Fatalf("got %+v", es)
	}
}

// A serious alarm that keeps coming back in short spells rings once.
func TestAlarmPolicy_FlappingSeriousRingsOnce(t *testing.T) {
	step := policyStepper(t, time.Unix(3_800_000, 0))
	s := alarmOf("S", "serious")
	var rang int
	for at := 3 * time.Second; at <= 4*time.Minute; at += 3 * time.Second {
		var es []events.Event
		if (at/(3*time.Second))%10 < 7 { // 21 s there, 9 s away
			es = step("printing", at, s)
		} else {
			es = step("printing", at)
		}
		for _, e := range es {
			if e.Kind == events.PrinterError {
				rang++
			}
		}
	}
	if rang != 1 {
		t.Fatalf("rang %d times, want once", rang)
	}
}

// A fatal alarm already rung on its own is not listed again in "Print failed".
func TestAlarmPolicy_FailedSkipsAlarmsAlreadyRung(t *testing.T) {
	step := policyStepper(t, time.Unix(3_900_000, 0))
	f := alarmOf("F", "fatal")
	step("printing", 3*time.Second, f) // rings at once
	watchMu.Unlock()
	as := absorbForEnd("Fox", []webhook.RelayAlarm{f, alarmOf("S", "serious")}, time.Unix(3_900_010, 0))
	watchMu.Lock()
	if len(as) != 1 || as[0].Code != "S" {
		t.Fatalf("got %+v", as)
	}
}

func TestAlarmPolicy_QuietHoursBySeverity(t *testing.T) {
	ev := func(k events.Kind, sevs ...string) events.Event {
		e := events.Event{Kind: k}
		for _, s := range sevs {
			e.Alarms = append(e.Alarms, events.Alarm{Severity: s})
		}
		if len(sevs) > 0 {
			e.Severity = sevs[0]
		}
		return e
	}
	for _, c := range []struct {
		name          string
		e             events.Event
		rings, urgent bool
	}{
		{"fatal", ev(events.PrinterError, "fatal"), true, true},
		{"serious", ev(events.PrinterError, "serious"), true, true},
		{"common", ev(events.PrinterError, "common"), false, false},
		{"info", ev(events.PrinterError, "info"), false, false},
		{"common then serious", ev(events.PrinterError, "common", "serious"), true, true},
		{"cleared serious", ev(events.PrinterAlarmCleared, "serious"), true, true},
		{"cleared common", ev(events.PrinterAlarmCleared, "common"), false, false},
		{"failed", ev(events.PrintFailed), true, true},
		{"paused", ev(events.PrintPaused), true, false},
		{"paused with serious alarm", ev(events.PrintPaused, "serious"), true, true},
		{"failed with fatal alarm", ev(events.PrintFailed, "fatal"), true, true},
		{"paused with common alarm", ev(events.PrintPaused, "common"), true, false},
		{"finished", ev(events.PrintFinished), true, false},
	} {
		if got := c.e.Rings(); got != c.rings {
			t.Errorf("%s: Rings = %v, want %v", c.name, got, c.rings)
		}
		if got := c.e.Urgent(); got != c.urgent {
			t.Errorf("%s: Urgent = %v, want %v", c.name, got, c.urgent)
		}
		if c.e.CarriesAlert() && !c.e.Loud() {
			t.Errorf("%s: carries an alert but is not loud", c.name)
		}
	}
}
