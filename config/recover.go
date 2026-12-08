package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"foxtrack-bridge/version"
)

// Recovery says that config.json was damaged and a backup was loaded in its
// place. The dashboard shows it as a banner.
type Recovery struct {
	From          string    // the backup file that was restored
	Date          time.Time // the day that backup was made
	CorruptBackup string    // where the damaged config.json was moved
	// Legacy is true when no backup had printers and the old config.json next
	// to the program was loaded instead. The banner then says so.
	Legacy bool
}

var (
	recoveredMu sync.Mutex
	recovered   *Recovery
)

// Recovered returns what LoadConfig restored from a backup, or nil when
// config.json loaded as it was.
func Recovered() *Recovery {
	recoveredMu.Lock()
	defer recoveredMu.Unlock()
	if recovered == nil {
		return nil
	}
	cp := *recovered
	return &cp
}

// SetRecovered replaces the recorded recovery (nil clears it). LoadConfig sets
// it itself; this exists for tests.
func SetRecovered(r *Recovery) {
	recoveredMu.Lock()
	defer recoveredMu.Unlock()
	if r == nil {
		recovered = nil
		return
	}
	cp := *r
	recovered = &cp
}

var datedBackupRe = regexp.MustCompile(`^config-(\d{4}-\d{2}-\d{2})\.json$`)

type backupCandidate struct {
	path string
	mod  time.Time
}

// backupCandidates lists every config copy that may hold a good config, newest
// first by modification time: the daily copies in backups/, and the copies the
// Bridge makes next to config.json before an import or a downgrade.
func backupCandidates() []backupCandidate {
	dir := ConfigDir()
	var out []backupCandidate
	add := func(d string, match func(string) bool) {
		entries, err := os.ReadDir(d)
		if err != nil {
			return
		}
		for _, e := range entries {
			if e.IsDir() || !match(e.Name()) {
				continue
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			out = append(out, backupCandidate{filepath.Join(d, e.Name()), fi.ModTime()})
		}
	}
	add(filepath.Join(dir, "backups"), func(n string) bool {
		return strings.HasPrefix(n, "config-") && strings.HasSuffix(n, ".json")
	})
	add(dir, func(n string) bool {
		return strings.HasPrefix(n, "config.json.before-import-") || strings.HasPrefix(n, "config.json.pre-downgrade")
	})
	sort.Slice(out, func(i, j int) bool {
		if !out[i].mod.Equal(out[j].mod) {
			return out[i].mod.After(out[j].mod)
		}
		return out[i].path > out[j].path
	})
	return out
}

// recoverFromBackups replaces a config.json that does not parse with the newest
// backup that parses and holds at least one printer. The damaged file is kept
// as config.json.corrupt-<timestamp> and the restored config is written to
// config.json. It reports false, changing nothing, when no backup works or the
// damaged file cannot be moved aside.
func recoverFromBackups(preferredPath string, parseErr error) (*Config, bool) {
	for _, c := range backupCandidates() {
		data, err := os.ReadFile(c.path)
		if err != nil {
			continue
		}
		cfg, err := ParseConfig(data)
		if err != nil || len(cfg.Printers) == 0 {
			log.Printf("[config] skipping backup %s: not a usable config", c.path)
			continue
		}
		moved, err := backupFile(preferredPath)
		if err != nil {
			log.Printf("ERROR: %s failed to load (%v) and could not be moved aside (%v)", preferredPath, parseErr, err)
			return nil, false
		}
		date := c.mod
		if m := datedBackupRe.FindStringSubmatch(filepath.Base(c.path)); m != nil {
			if d, err := time.ParseInLocation("2006-01-02", m[1], time.Local); err == nil {
				date = d
			}
		}
		// Write the restored config now, so a failure puts the damaged file back
		// rather than leaving the folder with no config.json at all.
		if err := SaveConfig(cfg); err != nil {
			log.Printf("ERROR: could not write the restored config (%v); leaving config.json as it was", err)
			if rerr := os.Rename(moved, preferredPath); rerr != nil {
				log.Printf("ERROR: could not put %s back: %v", preferredPath, rerr)
			}
			return nil, false
		}
		SetRecovered(&Recovery{From: c.path, Date: date, CorruptBackup: moved})
		log.Printf("ERROR: %s failed to load (%v); the damaged file was kept as %s and the copy from %s was restored", preferredPath, parseErr, moved, c.path)
		return cfg, true
	}
	return nil, false
}

// noteDowngrade keeps a copy of config.json when a newer build wrote it, before
// this build's first save rewrites it. The copy is config.json.pre-downgrade,
// or that name plus a timestamp when one already exists; a file already copied
// is not copied again.
func noteDowngrade(path string, data []byte, cfg *Config) {
	if cfg == nil || !version.IsValid(cfg.WrittenBy) || !version.IsValid(version.AppVersion) {
		return
	}
	if version.Compare(cfg.WrittenBy, version.AppVersion) <= 0 {
		return
	}
	existing, _ := filepath.Glob(path + ".pre-downgrade*")
	for _, e := range existing {
		if prev, err := os.ReadFile(e); err == nil && bytes.Equal(prev, data) {
			return
		}
	}
	dst := path + ".pre-downgrade"
	if _, err := os.Lstat(dst); err == nil {
		stamp := time.Now().Format("20060102-150405")
		dst = path + ".pre-downgrade-" + stamp
		for i := 2; ; i++ {
			if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
				break
			}
			dst = fmt.Sprintf("%s.pre-downgrade-%s-%d", path, stamp, i)
		}
	}
	if err := WriteFileAtomic(dst, data, 0600); err != nil {
		log.Printf("WARNING: config.json was written by version %s, newer than this build (%s), and the copy %s could not be made: %v", cfg.WrittenBy, version.AppVersion, dst, err)
		return
	}
	log.Printf("config.json was written by version %s, newer than this build (%s); a copy was kept as %s", cfg.WrittenBy, version.AppVersion, dst)
}

// retireLegacy renames the old config next to the program to
// config.json.migrated once its contents are safely in the preferred location.
// Never deletes, never overwrites an earlier .migrated file.
func retireLegacy(legacyPath, preferredPath string) {
	if legacyPath == preferredPath {
		return
	}
	dst := legacyPath + ".migrated"
	for i := 2; ; i++ {
		if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
			break
		}
		dst = fmt.Sprintf("%s.migrated-%d", legacyPath, i)
	}
	if err := os.Rename(legacyPath, dst); err != nil {
		log.Printf("WARNING: config moved to %s, but the old file %s could not be renamed: %v", preferredPath, legacyPath, err)
		return
	}
	log.Printf("config moved to %s; the old file was renamed to %s", preferredPath, dst)
}

// IsReadOnlyErr reports whether err means the folder or file cannot be written
// to: a read-only file system, or no permission (EACCES, EPERM, Windows access
// denied and write-protected).
func IsReadOnlyErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return true
	}
	if runtime.GOOS == "windows" {
		// ERROR_ACCESS_DENIED 5, ERROR_WRITE_PROTECT 19
		return errors.Is(err, syscall.Errno(5)) || errors.Is(err, syscall.Errno(19))
	}
	return false
}
