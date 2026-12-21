package config

import (
	"os"
	"path/filepath"
)

// Exists reports whether a config.json is already on disk, in the current or
// the old location. A start without one is a brand-new install.
func Exists() bool {
	for _, p := range []string{configPath(), legacyConfigPath()} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

const firstRunMarker = "first-run-done"

// IsFirstRun reports a start that has no config.json and has not been
// recorded as a first start before. The first start turns Start at Login on
// and opens the dashboard once; an existing install never counts, whatever
// its startup setting.
func IsFirstRun() bool {
	if Exists() {
		return false
	}
	_, err := os.Stat(filepath.Join(ConfigDir(), firstRunMarker))
	return err != nil
}

// MarkFirstRunDone records that the first start happened, so a Bridge that
// was quit before any printer was saved does not repeat it. It writes a
// small marker file beside the config, never into config.json.
func MarkFirstRunDone() error {
	dir := ConfigDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, firstRunMarker), []byte("1\n"), 0o600)
}

// CacheDir is where files the Bridge can fetch again (timelapse videos, the
// print cache) are kept: a "FoxTrack Bridge" folder under the user cache
// directory (LocalAppData on Windows). In Docker, or when ConfigDir was moved
// off its default (a data directory was chosen), it stays beside the config so
// everything lives in the one volume or folder.
func CacheDir() string {
	if inContainer() || ConfigDir() != defaultConfigDir() {
		return ConfigDir()
	}
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		return ConfigDir()
	}
	return filepath.Join(base, "FoxTrack Bridge")
}

// defaultConfigDir is ConfigDir with no override applied.
func defaultConfigDir() string {
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		exe, _ := os.Executable()
		return filepath.Join(filepath.Dir(exe), "config")
	}
	return filepath.Join(base, "FoxTrack-Bridge")
}

func inContainer() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil
}
