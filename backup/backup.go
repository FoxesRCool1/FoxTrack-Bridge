// Package backup keeps daily copies of the Bridge's config.json, history.json
// and history.jsonl in <config dir>/backups/, retaining the newest 7 of each.
package backup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"foxtrack-bridge/config"
)

const (
	// maxCopies is how many dated copies of each file are kept.
	maxCopies = 7
	// interval is how often Loop runs a backup.
	interval = 6 * time.Hour
	// minHistoryPercent: a history copy smaller than this share of the newest
	// existing copy is skipped, so a truncated or emptied history never
	// replaces a good one in the rotation.
	minHistoryPercent = 50
)

var (
	configCopyRe       = regexp.MustCompile(`^config-\d{4}-\d{2}-\d{2}\.json$`)
	historyCopyRe      = regexp.MustCompile(`^history-\d{4}-\d{2}-\d{2}\.json$`)
	historyLinesCopyRe = regexp.MustCompile(`^history-\d{4}-\d{2}-\d{2}\.jsonl$`)
	// safetyCopyRe is the copy a restore makes of the current config first.
	safetyCopyRe = regexp.MustCompile(`^config-before-restore-\d{8}-\d{6}(-\d+)?\.json$`)
	// listedRe is every config copy that List shows and ReadConfig serves.
	listedRe = regexp.MustCompile(`^config-[A-Za-z0-9-]+\.json$`)
)

// kind is one file that is backed up.
type kind struct {
	src      string
	prefix   string
	ext      string
	re       *regexp.Regexp
	validate func(data []byte) error
	// minSize: skip a copy under 50% of the newest existing copy.
	minSize bool
}

var kinds = []kind{
	{"config.json", "config-", ".json", configCopyRe, validConfig, false},
	{"history.json", "history-", ".json", historyCopyRe, validHistory, true},
	{"history.jsonl", "history-", ".jsonl", historyLinesCopyRe, validHistoryLines, true},
}

// Run copies config.json, history.json and history.jsonl from dir (if present)
// to dir/backups/<name>-YYYY-MM-DD.<ext>, skipping a copy for today that
// already exists, and prunes each kind down to the newest maxCopies by
// modification time. A file that does not parse (or a history file far smaller
// than the last copy) is not copied, so a bad file never replaces good copies;
// the reason is logged. A missing or unreadable source file is logged and
// skipped rather than failing the run; the sources themselves are never touched.
func Run(dir string, now time.Time) error {
	dir = filepath.Clean(dir)
	backups := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backups, 0700); err != nil {
		return err
	}
	date := now.Format("2006-01-02")

	for _, k := range kinds {
		src := filepath.Join(dir, k.src)
		data, err := os.ReadFile(src)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("[backup] could not read %s: %v", k.src, err)
			}
			continue
		}
		if err := k.validate(data); err != nil {
			log.Printf("[backup] %s is not usable (%v), not copying it", k.src, err)
			continue
		}
		dst := filepath.Join(backups, k.prefix+date+k.ext)
		if _, err := os.Stat(dst); err == nil {
			// Today's copy already exists; skip it.
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if k.minSize {
			if prev, ok := newestSize(backups, k.re); ok && int64(len(data))*100 < prev*minHistoryPercent {
				log.Printf("[backup] %s is %d bytes, under %d%% of the newest copy (%d bytes); not copying it", k.src, len(data), minHistoryPercent, prev)
				continue
			}
		}
		if err := config.WriteFileAtomic(dst, data, 0600); err != nil {
			return err
		}
	}

	for _, re := range []*regexp.Regexp{configCopyRe, historyCopyRe, historyLinesCopyRe} {
		if err := prune(backups, re, maxCopies); err != nil {
			return err
		}
	}
	return prune(backups, safetyCopyRe, 5)
}

// validConfig reports whether data is a JSON object with a top-level "printers" key.
func validConfig(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if _, ok := fields["printers"]; !ok {
		return errors.New(`no "printers" key`)
	}
	return nil
}

func validHistory(data []byte) error {
	if !json.Valid(data) {
		return errors.New("not valid JSON")
	}
	return nil
}

// validHistoryLines checks that every non-empty line is a JSON value. The last
// line may be torn (the file is appended to while it is copied): it is let
// through when the file does not end with a newline.
func validHistoryLines(data []byte) error {
	lines := bytes.Split(data, []byte("\n"))
	last := len(lines) - 1
	for i, ln := range lines {
		ln = bytes.TrimSpace(ln)
		if len(ln) == 0 || json.Valid(ln) {
			continue
		}
		if i == last {
			continue // no trailing newline: a write that was cut off
		}
		return fmt.Errorf("line %d is not valid JSON", i+1)
	}
	return nil
}

// matching returns the files in dir that match re, newest modification time
// first (name breaks ties).
func matching(dir string, re *regexp.Regexp) ([]os.FileInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []os.FileInfo
	for _, e := range entries {
		if e.IsDir() || !re.MatchString(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, fi)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModTime().Equal(out[j].ModTime()) {
			return out[i].ModTime().After(out[j].ModTime())
		}
		return out[i].Name() > out[j].Name()
	})
	return out, nil
}

func newestSize(dir string, re *regexp.Regexp) (int64, bool) {
	files, err := matching(dir, re)
	if err != nil || len(files) == 0 {
		return 0, false
	}
	return files[0].Size(), true
}

// prune deletes the copies matching re that are older (by modification time,
// not by name) than the newest keep. Only files matching the pattern are touched.
func prune(dir string, re *regexp.Regexp, keep int) error {
	files, err := matching(dir, re)
	if err != nil {
		return err
	}
	for i := keep; i < len(files); i++ {
		if err := os.Remove(filepath.Join(dir, files[i].Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// Entry is one config backup as List reports it.
type Entry struct {
	Name     string    `json:"name"`
	ModTime  time.Time `json:"mod_time"`
	Size     int64     `json:"size"`
	Printers int       `json:"printers"`
	Valid    bool      `json:"valid"` // parses and holds a "printers" list
}

// List returns the config backups in dir/backups, newest first. dir is the
// data folder, as for Run. A missing backups folder is an empty list.
func List(dir string) ([]Entry, error) {
	backups := filepath.Join(filepath.Clean(dir), "backups")
	files, err := matching(backups, listedRe)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]Entry, 0, len(files))
	for _, fi := range files {
		e := Entry{Name: fi.Name(), ModTime: fi.ModTime(), Size: fi.Size()}
		if data, err := os.ReadFile(filepath.Join(backups, fi.Name())); err == nil {
			if cfg, err := config.ParseConfig(data); err == nil && validConfig(data) == nil {
				e.Valid = true
				e.Printers = len(cfg.Printers)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// ErrBadName is returned by ReadConfig for a name that is not a config backup.
var ErrBadName = errors.New("not a config backup name")

// ReadConfig returns the bytes of the named config backup in dir/backups. A
// name with a path in it, or anything but a config-*.json file name, is refused.
func ReadConfig(dir, name string) ([]byte, error) {
	if name != filepath.Base(name) || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || !listedRe.MatchString(name) {
		return nil, ErrBadName
	}
	return os.ReadFile(filepath.Join(filepath.Clean(dir), "backups", name))
}

// SafetyCopy copies the current config.json in dir to a config-before-restore
// file in dir/backups, so a restore can be undone. It returns the file name,
// or "" when there is no config.json to copy.
func SafetyCopy(dir string, now time.Time) (string, error) {
	dir = filepath.Clean(dir)
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	backups := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backups, 0700); err != nil {
		return "", err
	}
	base := "config-before-restore-" + now.Format("20060102-150405")
	name := base + ".json"
	for i := 2; ; i++ {
		if _, err := os.Lstat(filepath.Join(backups, name)); errors.Is(err, os.ErrNotExist) {
			break
		}
		name = fmt.Sprintf("%s-%d.json", base, i)
	}
	if err := config.WriteFileAtomic(filepath.Join(backups, name), data, 0600); err != nil {
		return "", err
	}
	_ = prune(backups, safetyCopyRe, 5)
	return name, nil
}

// Loop runs a backup once at startup and then every 6 hours. It never
// returns or panics.
func Loop() {
	runAndLog()
	for range time.Tick(interval) {
		runAndLog()
	}
}

func runAndLog() {
	if err := Run(config.ConfigDir(), time.Now()); err != nil {
		log.Printf("[backup] daily backup failed: %v", err)
	}
}
