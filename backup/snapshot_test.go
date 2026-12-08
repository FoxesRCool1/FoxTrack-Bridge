package backup

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSnapshotConfigCopiesAndPrunesToTen(t *testing.T) {
	dir := t.TempDir()
	want := []byte(`{"printers":[{"name":"A"}]}`)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), want, 0600); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var last string
	for i := 0; i < 13; i++ {
		now := base.Add(time.Duration(i) * time.Second)
		p, err := SnapshotConfig(dir, "delete", now)
		if err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, now, now)
		last = p
	}
	if filepath.Base(last) != "config-before-delete-20260102-030417.json" {
		t.Errorf("name = %s", filepath.Base(last))
	}
	got, _ := os.ReadFile(last)
	if string(got) != string(want) {
		t.Errorf("copy = %s", got)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "backups", "config-before-delete-*.json"))
	if len(files) != maxSnapshots {
		t.Errorf("kept %d, want %d", len(files), maxSnapshots)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups", "config-before-delete-20260102-030405.json")); err == nil {
		t.Error("the oldest snapshot was not pruned")
	}
}

func TestSnapshotConfigWithoutConfigIsNotAnError(t *testing.T) {
	p, err := SnapshotConfig(t.TempDir(), "delete", time.Now())
	if p != "" || err != nil {
		t.Errorf("got %q, %v", p, err)
	}
}
