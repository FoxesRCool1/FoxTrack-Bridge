package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"foxtrack-bridge/version"
)

// dataDir points the data folder at a fresh temp dir (no legacy lookup).
func dataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(DataDirEnv, dir)
	SetRecovered(nil)
	t.Cleanup(func() { SetRecovered(nil) })
	return dir
}

func writeAt(t *testing.T, path, body string, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestLoadConfig_RestoresNewestGoodBackup(t *testing.T) {
	dir := dataDir(t)
	now := time.Now()
	writeAt(t, filepath.Join(dir, "config.json"), "{broken", now)
	b := filepath.Join(dir, "backups")
	writeAt(t, filepath.Join(b, "config-2026-12-03.json"), "{truncated", now.Add(-1*time.Hour))
	writeAt(t, filepath.Join(b, "config-2026-12-02.json"), `{"api_key":"mid","printers":[{"id":"m1","name":"Middle"}]}`, now.Add(-24*time.Hour))
	writeAt(t, filepath.Join(b, "config-2026-12-01.json"), `{"api_key":"old","printers":[{"id":"o1","name":"Oldest"}]}`, now.Add(-48*time.Hour))

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Printers) != 1 || cfg.Printers[0].ID != "m1" || cfg.APIKey != "mid" {
		t.Fatalf("restored %+v, want the middle backup", cfg)
	}
	saved, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	if !strings.Contains(string(saved), `"Middle"`) {
		t.Fatalf("config.json was not rewritten from the backup: %s", saved)
	}
	corrupt, _ := filepath.Glob(filepath.Join(dir, "config.json.corrupt-*"))
	if len(corrupt) != 1 {
		t.Fatalf("corrupt copies = %v, want one", corrupt)
	}
	if kept, _ := os.ReadFile(corrupt[0]); string(kept) != "{broken" {
		t.Fatalf("damaged file not preserved: %q", kept)
	}
	r := Recovered()
	if r == nil || filepath.Base(r.From) != "config-2026-12-02.json" || r.CorruptBackup != corrupt[0] {
		t.Fatalf("Recovered() = %+v", r)
	}
	if r.Date.Format("2006-01-02") != "2026-12-02" {
		t.Fatalf("Recovered().Date = %v", r.Date)
	}
}

func TestLoadConfig_NoGoodBackupIsCorrupt(t *testing.T) {
	dir := dataDir(t)
	now := time.Now()
	writeAt(t, filepath.Join(dir, "config.json"), "{broken", now)
	// one backup that parses but has no printers, one that does not parse
	writeAt(t, filepath.Join(dir, "backups", "config-2026-12-02.json"), `{"printers":[]}`, now)
	writeAt(t, filepath.Join(dir, "backups", "config-2026-12-01.json"), "nope", now)

	if _, err := LoadConfig(); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v, want ErrCorrupt", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(got) != "{broken" {
		t.Fatalf("config.json was touched: %q", got)
	}
	if Recovered() != nil {
		t.Fatalf("Recovered() = %+v, want nil", Recovered())
	}
}

func TestLoadConfig_NoGoodBackupFallsBackToLegacy(t *testing.T) {
	xdg, legacyDir := useLegacyDir(t)
	SetRecovered(nil)
	writeLegacyLocation(t, legacyDir, `{"printers":[{"id":"p1","name":"Legacy"}]}`)
	fb := filepath.Join(xdg, "FoxTrack-Bridge")
	writeAt(t, filepath.Join(fb, "config.json"), "{broken", time.Now())
	writeAt(t, filepath.Join(fb, "backups", "config-2026-12-01.json"), "nope", time.Now())

	cfg, err := LoadConfig()
	if err != nil || len(cfg.Printers) != 1 || cfg.Printers[0].Name != "Legacy" {
		t.Fatalf("LoadConfig = %+v, %v; want the legacy printer", cfg, err)
	}
	// Never silently: the banner says the old copy next to the program was used.
	r := Recovered()
	if r == nil || !r.Legacy || r.CorruptBackup == "" {
		t.Fatalf("Recovered() = %+v, want a legacy recovery with the damaged file kept", r)
	}
	SetRecovered(nil)
}

func TestLoadConfig_OldMigratedFileIsNeverRead(t *testing.T) {
	_, legacyDir := useLegacyDir(t)
	writeLegacyLocation(t, legacyDir, `{"printers":[{"id":"p1","name":"A"}]}`)
	if err := os.Rename(filepath.Join(legacyDir, "config.json"), filepath.Join(legacyDir, "config.json.migrated")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want a fresh start", err)
	}
}

func TestUnknownKeysSurviveLoadSaveAndClone(t *testing.T) {
	dir := dataDir(t)
	body := `{"api_key":"k","from_newer":{"a":[1,2]},"printers":[{"id":"p1","name":"M","newer_field":7},{"id":"p2","name":"N"}]}`
	// a printer ID backfill forces a save on load
	writeAt(t, filepath.Join(dir, "config.json"), strings.Replace(body, `{"id":"p2","name":"N"}`, `{"name":"N","other":"x"}`, 1), time.Now())

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	onDisk, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	for _, want := range []string{`"from_newer"`, `"newer_field": 7`, `"other": "x"`} {
		if !strings.Contains(string(onDisk), want) {
			t.Fatalf("after load+save %q is missing:\n%s", want, onDisk)
		}
	}

	cl := cfg.Clone()
	cfg.Printers[0].extra["newer_field"] = []byte(`99`)
	cfg.extra["from_newer"] = []byte(`0`)
	if err := SaveConfig(cl); err != nil {
		t.Fatal(err)
	}
	onDisk, _ = os.ReadFile(filepath.Join(dir, "config.json"))
	if !strings.Contains(string(onDisk), `"newer_field": 7`) || strings.Contains(string(onDisk), `"from_newer": 0`) {
		t.Fatalf("Clone shares unknown keys with the original:\n%s", onDisk)
	}
	again, err := LoadConfig()
	if err != nil || string(again.Printers[0].extra["newer_field"]) != "7" {
		t.Fatalf("reload lost the key: %+v %v", again, err)
	}
}

func TestKnownFieldWinsOverKeptKey(t *testing.T) {
	cfg := &Config{APIKey: "new", extra: map[string]json.RawMessage{"API_KEY": []byte(`"stale"`), "x": []byte(`1`)}}
	b, err := cfg.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "stale") || !strings.Contains(string(b), `"x":1`) {
		t.Fatalf("marshal = %s", b)
	}
}

func TestCarryUnknown(t *testing.T) {
	old, err := ParseConfig([]byte(`{"top":1,"printers":[{"id":"a","name":"A","k":"v"},{"id":"b","name":"B"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	next := &Config{Printers: []Printer{{ID: "a", Name: "Renamed"}, {Name: "B"}, {ID: "new", Name: "C"}}}
	CarryUnknown(next, old)
	if string(next.extra["top"]) != "1" || string(next.Printers[0].extra["k"]) != `"v"` || next.Printers[2].extra != nil {
		t.Fatalf("carried = %+v", next)
	}
	next.Printers[0].extra["k"][0] = 'X'
	if string(old.Printers[0].extra["k"]) != `"v"` {
		t.Fatalf("CarryUnknown aliased the old config")
	}
}

func TestWrittenByAndDowngradeCopy(t *testing.T) {
	dir := dataDir(t)
	defer func(v string) { version.AppVersion = v }(version.AppVersion)
	version.AppVersion = "2.0.0"
	p := filepath.Join(dir, "config.json")
	newer := `{"written_by":"3.1.0","printers":[{"id":"p1","name":"M"}]}`
	writeAt(t, p, newer, time.Now())

	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p + ".pre-downgrade"); string(got) != newer {
		t.Fatalf("pre-downgrade copy = %q", got)
	}
	// Loading the same file again does not make a second copy.
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(p + ".pre-downgrade*"); len(m) != 1 {
		t.Fatalf("copies = %v, want one", m)
	}
	// A different newer file does not overwrite the first copy.
	newer2 := `{"written_by":"3.2.0","printers":[{"id":"p1","name":"M2"}]}`
	writeAt(t, p, newer2, time.Now())
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p + ".pre-downgrade"); string(got) != newer {
		t.Fatalf("existing pre-downgrade copy was overwritten: %q", got)
	}
	if m, _ := filepath.Glob(p + ".pre-downgrade-*"); len(m) != 1 {
		t.Fatalf("timestamped copies = %v, want one", m)
	}

	// A save stamps this build's version.
	cfg, _ := LoadConfig()
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); !strings.Contains(string(got), `"written_by": "2.0.0"`) {
		t.Fatalf("written_by not stamped: %s", got)
	}
	// Same or older version: no copy.
	before, _ := filepath.Glob(p + ".pre-downgrade*")
	if _, err := LoadConfig(); err != nil {
		t.Fatal(err)
	}
	if after, _ := filepath.Glob(p + ".pre-downgrade*"); len(after) != len(before) {
		t.Fatalf("copy made for a file this build wrote")
	}
}

func TestWriteFileAtomic_RetriesRename(t *testing.T) {
	dir := t.TempDir()
	calls, sleeps := 0, 0
	defer func(r func(string, string) error, s func(time.Duration)) { renameFile, renameSleep = r, s }(renameFile, renameSleep)
	renameFile = func(a, b string) error {
		calls++
		if calls < 5 {
			return &os.LinkError{Op: "rename", Old: a, New: b, Err: syscall.EACCES}
		}
		return os.Rename(a, b)
	}
	renameSleep = func(time.Duration) { sleeps++ }
	p := filepath.Join(dir, "f")
	if err := WriteFileAtomic(p, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if calls != 5 || sleeps != 4 {
		t.Fatalf("calls=%d sleeps=%d", calls, sleeps)
	}
	if got, _ := os.ReadFile(p); string(got) != "x" {
		t.Fatalf("content %q", got)
	}

	// Gives up after the attempt limit and reports the error.
	calls, sleeps = 0, 0
	renameFile = func(a, b string) error { calls++; return syscall.EACCES }
	if err := WriteFileAtomic(p, []byte("y"), 0600); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("err = %v", err)
	}
	if calls != renameAttempts {
		t.Fatalf("calls = %d, want %d", calls, renameAttempts)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "f.tmp-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestIsReadOnlyErr(t *testing.T) {
	for _, e := range []error{syscall.EROFS, syscall.EACCES, syscall.EPERM, os.ErrPermission,
		&os.PathError{Op: "open", Path: "x", Err: syscall.EROFS}} {
		if !IsReadOnlyErr(e) {
			t.Errorf("IsReadOnlyErr(%v) = false", e)
		}
	}
	for _, e := range []error{nil, os.ErrNotExist, errors.New("boom")} {
		if IsReadOnlyErr(e) {
			t.Errorf("IsReadOnlyErr(%v) = true", e)
		}
	}
}
