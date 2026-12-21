package mqtt

import (
	"bytes"
	"log"
	"strings"
	"testing"
	"time"

	"foxtrack-bridge/internal/logging"
)

func TestReportLineFilter(t *testing.T) {
	t.Setenv("FOXTRACK_BRIDGE_DEBUG", "")
	logging.SetConfigDebug(false)
	cases := []struct {
		name                string
		prevS, s, prevF, f  string
		alarms, first, want bool
	}{
		{"steady print report", "printing", "printing", "a.3mf", "a.3mf", false, false, false},
		{"state change", "printing", "paused", "a.3mf", "a.3mf", false, false, true},
		{"file change", "printing", "printing", "a.3mf", "b.3mf", false, false, true},
		{"alarm set change", "printing", "printing", "a.3mf", "a.3mf", true, false, true},
		{"first report after connect", "connected", "printing", "", "a.3mf", false, true, true},
		{"first report after connect, nothing else new", "connected", "idle", "", "", false, true, true},
	}
	for _, c := range cases {
		if got := reportLineWanted(c.prevS, c.s, c.prevF, c.f, c.alarms, c.first); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	t.Setenv("FOXTRACK_BRIDGE_DEBUG", "1")
	if !reportLineWanted("printing", "printing", "a", "a", false, false) {
		t.Error("debug switch should log every report")
	}
}

// 20 printers at 1 report/s for a minute: only the change lines are written.
func TestTwentyPrinterReplayWritesOnlyChanges(t *testing.T) {
	t.Setenv("FOXTRACK_BRIDGE_DEBUG", "")
	logging.SetConfigDebug(false)
	wanted := 0
	for p := 0; p < 20; p++ {
		prev := "connected"
		for sec := 0; sec < 60; sec++ {
			status := "printing"
			if reportLineWanted(prev, status, "a.3mf", "a.3mf", false, prev == "connected") {
				wanted++
			}
			prev = status
		}
	}
	if wanted != 20 { // one first-report line per printer
		t.Errorf("%d lines for 1200 reports, want 20", wanted)
	}
}

func TestLogLimitedHoldsBackRepeats(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer log.SetOutput(log.Writer())
	old := repeatLimiter
	now := time.Unix(5_000_000, 0)
	repeatLimiter = logging.NewLimiter()
	repeatLimiter.Now = func() time.Time { return now }
	defer func() { repeatLimiter = old }()

	for i := 0; i < 20; i++ {
		logLimited("[%s] disconnected: %v; retrying in 5s", "P1", "boom")
		now = now.Add(5 * time.Second)
	}
	out := buf.String()
	if n := strings.Count(out, "disconnected: boom"); n != 7 { // 3 + summary(1 line also carries the text) + 3
		t.Errorf("unexpected line count %d:\n%s", n, out)
	}
	if !strings.Contains(out, "(repeated ") {
		t.Errorf("no repeat summary:\n%s", out)
	}
	if strings.Count(out, "\n") > 10 {
		t.Errorf("20 identical lines wrote %d lines:\n%s", strings.Count(out, "\n"), out)
	}
}
