package backup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, path, body string, mod time.Time) {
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

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func TestPrunesByModTimeNotName(t *testing.T) {
	dir := t.TempDir()
	b := filepath.Join(dir, "backups")
	base := time.Now().Add(-100 * time.Hour)
	// Names sort the opposite way round to the modification times: the file
	// named newest is the oldest one on disk.
	for i := 0; i < 8; i++ {
		name := "config-2026-12-0" + string(rune('1'+i)) + ".json"
		put(t, filepath.Join(b, name), `{"printers":[]}`, base.Add(time.Duration(-i)*time.Hour))
	}
	put(t, filepath.Join(dir, "config.json"), `{"printers":[]}`, time.Now())
	if err := Run(dir, time.Date(2026, 12, 20, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(b, "config-2026-12-08.json")) {
		t.Fatalf("the oldest file by mtime (named newest) should have been pruned")
	}
	if !exists(filepath.Join(b, "config-2026-12-01.json")) || !exists(filepath.Join(b, "config-2026-12-20.json")) {
		t.Fatalf("a newer file was pruned")
	}
}

func TestHistoryBackupSkippedWhenMuchSmaller(t *testing.T) {
	dir := t.TempDir()
	b := filepath.Join(dir, "backups")
	big := `{"a":"` + strings.Repeat("x", 1000) + `"}`
	put(t, filepath.Join(b, "history-2026-12-01.json"), big, time.Now().Add(-time.Hour))
	put(t, filepath.Join(dir, "history.json"), `{"a":"x"}`, time.Now())
	if err := Run(dir, time.Date(2026, 12, 2, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(b, "history-2026-12-02.json")) {
		t.Fatalf("a history file under 50%% of the last copy was backed up")
	}
	// Just over half is fine.
	put(t, filepath.Join(dir, "history.json"), `{"a":"`+strings.Repeat("x", 600)+`"}`, time.Now())
	if err := Run(dir, time.Date(2026, 12, 3, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(b, "history-2026-12-03.json")) {
		t.Fatalf("a reasonable history file was not backed up")
	}
	// Unparseable history.json is skipped.
	put(t, filepath.Join(dir, "history.json"), `{"a":`+strings.Repeat("x", 2000), time.Now())
	if err := Run(dir, time.Date(2026, 12, 4, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(b, "history-2026-12-04.json")) {
		t.Fatalf("an unparseable history.json was backed up")
	}
}

func TestHistoryJSONLBackup(t *testing.T) {
	dir := t.TempDir()
	b := filepath.Join(dir, "backups")
	good := "{\"id\":1}\n\n{\"id\":2}\n"
	put(t, filepath.Join(dir, "history.jsonl"), good, time.Now())
	if err := Run(dir, time.Date(2026, 12, 2, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(b, "history-2026-12-02.jsonl")); string(got) != good {
		t.Fatalf("jsonl backup = %q", got)
	}

	// A torn last line (no trailing newline) is allowed; a bad middle line is not.
	put(t, filepath.Join(dir, "history.jsonl"), "{\"id\":1}\n{\"id\":2}\n{\"id\"", time.Now())
	if err := Run(dir, time.Date(2026, 12, 3, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(b, "history-2026-12-03.jsonl")) {
		t.Fatalf("a torn last line should be tolerated")
	}
	put(t, filepath.Join(dir, "history.jsonl"), "{\"id\":1}\nnot json\n{\"id\":2}\n", time.Now())
	if err := Run(dir, time.Date(2026, 12, 4, 0, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(b, "history-2026-12-04.jsonl")) {
		t.Fatalf("a jsonl file with a bad line in the middle was backed up")
	}

	// Its prune set is separate from history.json's.
	for i := 0; i < 9; i++ {
		d := time.Date(2026, 12, 10+i, 0, 0, 0, 0, time.Local)
		put(t, filepath.Join(dir, "history.jsonl"), good, time.Now())
		put(t, filepath.Join(dir, "history.json"), `{}`, time.Now())
		if err := Run(dir, d); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(filepath.Join(b, "history-"+d.Format("2006-01-02")+".jsonl"), d, d)
	}
	l, _ := filepath.Glob(filepath.Join(b, "history-*.jsonl"))
	j, _ := filepath.Glob(filepath.Join(b, "history-*.json"))
	if len(l) != 7 || len(j) != 7 {
		t.Fatalf("jsonl=%d json=%d, want 7 each", len(l), len(j))
	}
}

func TestListAndReadConfig(t *testing.T) {
	dir := t.TempDir()
	b := filepath.Join(dir, "backups")
	now := time.Now()
	put(t, filepath.Join(b, "config-2026-12-01.json"), `{"printers":[{"name":"a"},{"name":"b"}]}`, now.Add(-time.Hour))
	put(t, filepath.Join(b, "config-2026-12-02.json"), `{broken`, now)
	put(t, filepath.Join(b, "history-2026-12-02.json"), `{}`, now)
	put(t, filepath.Join(dir, "secret.json"), `top secret`, now)

	got, err := List(dir)
	if err != nil || len(got) != 2 {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if got[0].Name != "config-2026-12-02.json" || got[0].Valid {
		t.Fatalf("newest entry = %+v", got[0])
	}
	if got[1].Name != "config-2026-12-01.json" || !got[1].Valid || got[1].Printers != 2 {
		t.Fatalf("second entry = %+v", got[1])
	}
	if empty, err := List(t.TempDir()); err != nil || len(empty) != 0 {
		t.Fatalf("List of nothing = %v, %v", empty, err)
	}

	if data, err := ReadConfig(dir, "config-2026-12-01.json"); err != nil || !strings.Contains(string(data), `"a"`) {
		t.Fatalf("ReadConfig = %q, %v", data, err)
	}
	for _, name := range []string{"../secret.json", "..", "config-2026-12-01.json/../../secret.json", `..\secret.json`,
		"/etc/passwd", "history-2026-12-02.json", "config-x/../y.json", ""} {
		if _, err := ReadConfig(dir, name); !errors.Is(err, ErrBadName) {
			t.Errorf("ReadConfig(%q) err = %v, want ErrBadName", name, err)
		}
	}
	if _, err := ReadConfig(dir, "config-2030-01-01.json"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing backup err = %v", err)
	}
}

func TestSafetyCopy(t *testing.T) {
	dir := t.TempDir()
	if name, err := SafetyCopy(dir, time.Now()); err != nil || name != "" {
		t.Fatalf("no config.json: %q, %v", name, err)
	}
	put(t, filepath.Join(dir, "config.json"), `{"printers":[]}`, time.Now())
	now := time.Now()
	n1, err := SafetyCopy(dir, now)
	n2, err2 := SafetyCopy(dir, now)
	if err != nil || err2 != nil || n1 == n2 || n1 == "" {
		t.Fatalf("copies %q %q, %v %v", n1, n2, err, err2)
	}
	if got, _ := ReadConfig(dir, n1); string(got) != `{"printers":[]}` {
		t.Fatalf("copy holds %q", got)
	}
}
