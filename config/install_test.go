package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFirstRunOnlyWithoutConfigOrMarker(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	if !IsFirstRun() {
		t.Fatal("empty profile should be a first run")
	}
	if err := MarkFirstRunDone(); err != nil {
		t.Fatal(err)
	}
	if IsFirstRun() {
		t.Fatal("still a first run after the marker")
	}
}

func TestExistingConfigIsNeverFirstRun(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(configPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath(), []byte(`{"printers":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !Exists() || IsFirstRun() {
		t.Fatal("an existing config must not count as a first run")
	}
}

func TestCacheDirUnderUserCacheDirLeavesConfigAlone(t *testing.T) {
	if inContainer() {
		t.Skip("in a container the cache stays beside the config")
	}
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LocalAppData", cache)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	got := CacheDir()
	if got != filepath.Join(cache, "FoxTrack Bridge") {
		t.Fatalf("CacheDir = %s", got)
	}
	if CacheDir() == ConfigDir() {
		t.Fatal("cache should not be beside the config")
	}
}
