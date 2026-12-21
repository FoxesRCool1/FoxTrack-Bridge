package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"foxtrack-bridge/config"
)

// maxSnapshots is how many snapshots of one reason are kept.
const maxSnapshots = 10

var unsafeReasonChars = regexp.MustCompile(`[^a-z0-9-]+`)

// SnapshotConfig copies dir/config.json to
// dir/backups/config-before-<reason>-<YYYYMMDD-HHMMSS>.json, for a change that
// is hard to undo by hand (deleting a printer). It keeps the newest
// maxSnapshots copies for that reason, by modification time, and returns the
// path written. A config.json that does not exist yet is not an error: there is
// nothing to keep, so the path is empty. The source is never touched.
func SnapshotConfig(dir, reason string, now time.Time) (string, error) {
	reason = strings.Trim(unsafeReasonChars.ReplaceAllString(strings.ToLower(reason), "-"), "-")
	if reason == "" {
		reason = "change"
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	backups := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backups, 0700); err != nil {
		return "", err
	}
	prefix := "config-before-" + reason + "-"
	path := filepath.Join(backups, prefix+now.Format("20060102-150405")+".json")
	if err := config.WriteFileAtomic(path, data, 0600); err != nil {
		return "", err
	}
	return path, pruneSnapshots(backups, prefix)
}

// pruneSnapshots removes all but the newest maxSnapshots files in dir named
// prefix + a timestamp + ".json". A failure to remove one is returned after
// the rest have been tried.
func pruneSnapshots(dir, prefix string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type snap struct {
		path string
		mod  time.Time
	}
	var snaps []snap
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		snaps = append(snaps, snap{filepath.Join(dir, name), info.ModTime()})
	}
	if len(snaps) <= maxSnapshots {
		return nil
	}
	sort.Slice(snaps, func(i, j int) bool {
		if !snaps[i].mod.Equal(snaps[j].mod) {
			return snaps[i].mod.After(snaps[j].mod)
		}
		return snaps[i].path > snaps[j].path // same instant: the later timestamp is newer
	})
	var firstErr error
	for _, s := range snaps[maxSnapshots:] {
		if err := os.Remove(s.path); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("remove old snapshot: %w", err)
		}
	}
	return firstErr
}
