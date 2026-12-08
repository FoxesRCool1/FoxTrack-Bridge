package logging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotatorCapsSizeAndKeepsThreeFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs") // does not exist yet
	path := filepath.Join(dir, "bridge.log")
	r, err := NewRotator(path, 1000, 3)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	line := strings.Repeat("x", 99) + "\n" // 100 bytes
	for i := 0; i < 55; i++ {
		if _, err := r.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		info, _ := e.Info()
		if info.Size() > 1000 {
			t.Errorf("%s is %d bytes, over the 1000 cap", e.Name(), info.Size())
		}
	}
	want := []string{"bridge.log", "bridge.log.1", "bridge.log.2"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("files = %v, want %v (never more than 3)", names, want)
	}
}

func TestRotatorKeepsNewestLinesAndLeavesOtherFilesAlone(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "crash.log")
	os.WriteFile(other, []byte("earlier crash"), 0o600)
	r, _ := NewRotator(filepath.Join(dir, "bridge.log"), 50, 3)
	defer r.Close()
	for _, l := range []string{"one\n", strings.Repeat("a", 45) + "\n", strings.Repeat("b", 45) + "\n", strings.Repeat("c", 45) + "\n", "last\n"} {
		r.Write([]byte(l))
	}
	live, _ := os.ReadFile(filepath.Join(dir, "bridge.log"))
	if !strings.Contains(string(live), "last") {
		t.Errorf("live file lacks the newest line: %q", live)
	}
	if b, _ := os.ReadFile(other); string(b) != "earlier crash" {
		t.Errorf("crash.log was touched: %q", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "bridge.log.3")); err == nil {
		t.Error("a fourth file was kept")
	}
}

func TestRotatorAppendsToAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.log")
	os.WriteFile(path, []byte("before\n"), 0o600)
	r, _ := NewRotator(path, 1000, 3)
	r.Write([]byte("after\n"))
	r.Close()
	b, _ := os.ReadFile(path)
	if string(b) != "before\nafter\n" {
		t.Errorf("got %q", b)
	}
}

func TestRotatorDoesNotFailWhenFolderCannotBeMade(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocker, []byte("x"), 0o600)
	r, err := NewRotator(filepath.Join(blocker, "logs", "bridge.log"), 100, 3)
	if err == nil {
		t.Fatal("want an error when the folder cannot be made")
	}
	if n, werr := r.Write([]byte("still fine\n")); werr != nil || n != 11 {
		t.Errorf("Write = %d, %v; logging must never fail the caller", n, werr)
	}
}

func TestLimiterLetsThreeThroughThenSummarises(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter()
	l.Now = func() time.Time { return now }
	passed := 0
	for i := 0; i < 12; i++ { // one every 5s: 12 lines in a minute
		if ok, sum := l.Allow("[A] disconnected"); ok {
			passed++
		} else if sum != "" {
			t.Fatal("summary on a suppressed line")
		}
		now = now.Add(5 * time.Second)
	}
	if passed != 3 {
		t.Fatalf("passed %d lines in the first minute, want 3", passed)
	}
	ok, sum := l.Allow("[A] disconnected")
	if !ok || sum != "[A] disconnected (repeated 9 times)" {
		t.Errorf("next window: ok=%v summary=%q", ok, sum)
	}
	// A different line is independent.
	if ok, _ := l.Allow("[B] disconnected"); !ok {
		t.Error("another printer's line was held back")
	}
}

func TestDebugSwitch(t *testing.T) {
	t.Setenv("FOXTRACK_BRIDGE_DEBUG", "")
	SetConfigDebug(false)
	if Debug() {
		t.Fatal("debug on by default")
	}
	t.Setenv("FOXTRACK_BRIDGE_DEBUG", "1")
	if !Debug() {
		t.Error("env var did not turn debug on")
	}
	t.Setenv("FOXTRACK_BRIDGE_DEBUG", "")
	SetConfigDebug(true)
	defer SetConfigDebug(false)
	if !Debug() {
		t.Error("debug_log did not turn debug on")
	}
}
