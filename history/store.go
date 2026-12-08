package history

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/version"
)

const (
	liveName    = "history.jsonl"
	legacyName  = "history.json"
	pendingName = "pending-history.json"
	// compactSlack is how far past MaxRecords the live file may grow before
	// the oldest records move to the archive.
	compactSlack = 500
)

// mu guards the store state and every file operation.
var mu sync.Mutex

// st is the open store for the current data folder; it is replaced when the
// folder changes (tests, --data-dir).
var st *state

// recKey identifies a print: the same printer, file, start and end is the same
// record, whichever file it came from.
type recKey struct {
	printer    string
	file       string
	start, end int64
}

func (r Record) key() recKey { return recKey{r.PrinterName, r.FileName, r.StartTime, r.EndTime} }

// lineInfo is the part of a stored line the store looks at without decoding
// the temperature samples.
type lineInfo struct {
	PrinterName string `json:"printer_name"`
	FileName    string `json:"file_name"`
	StartTime   int64  `json:"start_time"`
	EndTime     int64  `json:"end_time"`
	WrittenBy   string `json:"written_by"`
}

func (l lineInfo) key() recKey { return recKey{l.PrinterName, l.FileName, l.StartTime, l.EndTime} }

// sortKey is the time a record is ordered by.
func (l lineInfo) sortKey() int64 {
	if l.EndTime > 0 {
		return l.EndTime
	}
	return l.StartTime
}

type state struct {
	dir       string
	ready     bool
	legacy    bool // migration failed: history.json stays the store
	keys      map[recKey]struct{}
	count     int // valid lines in the live file
	newerSeen bool
	guardDone bool
	pending   []Record
	retrying  bool
	lite      *liteCache
}

type liteCache struct {
	size  int64
	mtime time.Time
	recs  []Record // file order, no samples
	order []int    // indexes into recs, newest first
}

// Test hooks and tuning for the background retry.
var (
	retryBase = 5 * time.Second
	retryMax  = 5 * time.Minute

	// migrateHook, when set by a test, runs on the temp file before the
	// migration checks it.
	migrateHook func(tmp string)
)

func (s *state) path(name string) string { return filepath.Join(s.dir, name) }

// ensure returns the store for the current data folder, opening it on first
// use. The state is returned even when opening fails (err set), so a pending
// print still has somewhere to wait; the next call tries to open again.
func ensure() (*state, error) {
	dir := config.ConfigDir()
	if st == nil || st.dir != dir {
		s := &state{dir: dir}
		s.loadPending()
		st = s
		if len(s.pending) > 0 {
			s.startRetry()
		}
	}
	if !st.ready {
		if err := st.init(); err != nil {
			return st, err
		}
		st.ready = true
		st.dropSavedPending()
	}
	return st, nil
}

func (s *state) init() error {
	s.keys = map[recKey]struct{}{}
	s.count = 0
	s.newerSeen = false
	s.legacy = false
	live := s.path(liveName)
	os.Remove(live + ".tmp") // a crash mid-migration leaves this; it is rebuilt
	_, err := os.Stat(live)
	switch {
	case err == nil:
		if err := s.scanLive(); err != nil {
			return err
		}
		s.scanArchives()
		s.importLegacy()
	case os.IsNotExist(err):
		s.scanArchives()
		s.migrate()
	default:
		return err
	}
	return nil
}

// ── reading lines ─────────────────────────────────────────────────────────

// scanLines calls fn for every non-empty line of path. ok is false for a line
// that is not a JSON record (a torn last line after a crash, say).
func scanLines(path string, fn func(line []byte, info lineInfo, ok bool)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if t := bytes.TrimSpace(line); len(t) > 0 {
			var info lineInfo
			ok := json.Unmarshal(t, &info) == nil
			fn(t, info, ok)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readLines returns the valid lines of path in order, and the damaged ones.
func readLines(path string) (lines [][]byte, infos []lineInfo, bad [][]byte, err error) {
	err = scanLines(path, func(line []byte, info lineInfo, ok bool) {
		cp := bytes.Clone(line)
		if !ok {
			bad = append(bad, cp)
			return
		}
		lines = append(lines, cp)
		infos = append(infos, info)
	})
	return
}

func (s *state) scanLive() error {
	s.count = 0
	bad := 0
	err := scanLines(s.path(liveName), func(_ []byte, info lineInfo, ok bool) {
		if !ok {
			bad++
			return
		}
		s.count++
		s.keys[info.key()] = struct{}{}
		if info.WrittenBy != "" && version.IsValid(info.WrittenBy) && version.IsValid(version.AppVersion) &&
			version.Compare(info.WrittenBy, version.AppVersion) > 0 {
			s.newerSeen = true
		}
	})
	if bad > 0 {
		log.Printf("[history] skipped %d damaged line(s) in %s", bad, liveName)
	}
	return err
}

func (s *state) scanArchives() {
	files, _ := filepath.Glob(s.path("history-archive-*.jsonl"))
	for _, f := range files {
		if err := scanLines(f, func(_ []byte, info lineInfo, ok bool) {
			if ok {
				s.keys[info.key()] = struct{}{}
			}
		}); err != nil {
			log.Printf("[history] could not read %s: %v", filepath.Base(f), err)
		}
	}
}

// ── history.json (v2.1 to v2.6.6) ─────────────────────────────────────────

// streamArray calls fn with each element of the JSON array in path. On a
// parse error it stops and returns an error wrapping ErrCorrupt; the elements
// before it have been passed to fn already.
func streamArray(path string, fn func(json.RawMessage)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(bufio.NewReaderSize(f, 1<<20))
	tok, err := dec.Token()
	if err == io.EOF {
		return fmt.Errorf("%w: empty file", ErrCorrupt)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return fmt.Errorf("%w: not a list", ErrCorrupt)
	}
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		fn(raw)
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	return nil
}

// readArray reads a history.json style file. It returns the records it could
// read; err wraps ErrCorrupt when the file broke off or is not a list, and is
// another error when it could not be read at all.
func readArray(path string, thin bool) ([]Record, error) {
	var out []Record
	err := streamArray(path, func(raw json.RawMessage) {
		var r Record
		if json.Unmarshal(raw, &r) != nil {
			return
		}
		if thin {
			r.TempSamples = thinSamples(r.TempSamples, MaxStoredTempSamples)
		}
		out = append(out, r)
	})
	return out, err
}

func copyFile(src, dst string, excl bool) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if excl {
		flags = os.O_WRONLY | os.O_CREATE | os.O_EXCL
	}
	out, err := os.OpenFile(dst, flags, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// backupCorrupt copies a history file that failed to parse to
// <name>.corrupt-<timestamp>. The original is left in place.
func backupCorrupt(p string) (string, error) {
	backup := p + ".corrupt-" + time.Now().Format("20060102-150405")
	if _, err := os.Stat(backup); err == nil {
		backup += "-" + strconv.FormatInt(time.Now().UnixNano()%1e6, 10)
	}
	return backup, copyFile(p, backup, true)
}

// migrate builds history.jsonl from history.json. The new file is written to
// history.jsonl.tmp, synced, read back, and renamed into place only when the
// record count matches; otherwise history.json stays the store (legacy mode)
// and the next start tries again. history.json itself is never changed.
func (s *state) migrate() {
	src := s.path(legacyName)
	if _, err := os.Stat(src); err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[history] cannot look at %s: %v", legacyName, err)
			s.legacy = true
		}
		return
	}
	recs, err := readArray(src, true)
	if err != nil {
		if !errors.Is(err, ErrCorrupt) {
			log.Printf("[history] cannot read %s, so it is kept as the history for now: %v", legacyName, err)
			s.legacy = true
			return
		}
		backup, berr := backupCorrupt(src)
		if berr != nil {
			log.Printf("[history] %s is damaged (%v) and could not be backed up (%v); keeping it as the history for now", legacyName, err, berr)
			s.legacy = true
			return
		}
		log.Printf("[history] %s is damaged (%v); kept %d record(s) and a copy in %s", legacyName, err, len(recs), filepath.Base(backup))
	}
	live := s.path(liveName)
	tmp := live + ".tmp"
	if err := writeLinesFile(tmp, recs); err != nil {
		os.Remove(tmp)
		log.Printf("[history] migration to %s failed (%v); %s stays the history", liveName, err, legacyName)
		s.legacy = true
		return
	}
	if migrateHook != nil {
		migrateHook(tmp)
	}
	n := 0
	if err := scanLines(tmp, func(_ []byte, _ lineInfo, ok bool) {
		if ok {
			n++
		}
	}); err != nil || n != len(recs) {
		os.Remove(tmp)
		log.Printf("[history] migration check failed (%d of %d records, err %v); %s stays the history", n, len(recs), err, legacyName)
		s.legacy = true
		return
	}
	if err := os.Rename(tmp, live); err != nil {
		os.Remove(tmp)
		log.Printf("[history] could not move the migrated history into place (%v); %s stays the history", err, legacyName)
		s.legacy = true
		return
	}
	s.count = len(recs)
	for _, r := range recs {
		s.keys[r.key()] = struct{}{}
	}
	log.Printf("[history] migrated %d record(s) from %s to %s", len(recs), legacyName, liveName)
}

func writeLinesFile(path string, recs []Record) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	for _, r := range recs {
		r.SampleCount = 0
		line, err := json.Marshal(r)
		if err == nil {
			_, err = w.Write(append(line, '\n'))
		}
		if err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// importLegacy adds records an older Bridge wrote to history.json (after a
// downgrade) that are not in the store yet.
func (s *state) importLegacy() {
	src := s.path(legacyName)
	if _, err := os.Stat(src); err != nil {
		return
	}
	add, err := s.newFrom(src)
	if err != nil {
		log.Printf("[history] reading %s for new prints: %v", legacyName, err)
	}
	if len(add) == 0 {
		return
	}
	if err := s.write(add); err != nil {
		log.Printf("[history] could not import %d print(s) from %s: %v", len(add), legacyName, err)
		return
	}
	log.Printf("[history] imported %d print(s) from %s", len(add), legacyName)
	s.maybeCompact()
}

// newFrom returns the records in the array file that are not in the store,
// without duplicates, thinned for the new file.
func (s *state) newFrom(path string) ([]Record, error) {
	var add []Record
	seen := map[recKey]struct{}{}
	err := streamArray(path, func(raw json.RawMessage) {
		var li lineInfo
		if json.Unmarshal(raw, &li) != nil {
			return
		}
		k := li.key()
		if _, ok := s.keys[k]; ok {
			return
		}
		if _, ok := seen[k]; ok {
			return
		}
		var r Record
		if json.Unmarshal(raw, &r) != nil {
			return
		}
		seen[k] = struct{}{}
		r.TempSamples = thinSamples(r.TempSamples, MaxStoredTempSamples)
		add = append(add, r)
	})
	return add, err
}

// ── writing ───────────────────────────────────────────────────────────────

// write appends records to the store and remembers their keys.
func (s *state) write(recs []Record) error {
	if len(recs) == 0 {
		return nil
	}
	if s.legacy {
		return s.legacyAppend(recs)
	}
	lines := make([][]byte, 0, len(recs))
	for _, r := range recs {
		r.SampleCount = 0
		line, err := json.Marshal(r)
		if err != nil {
			return err
		}
		lines = append(lines, line)
	}
	if err := s.appendLines(lines); err != nil {
		return err
	}
	for _, r := range recs {
		s.keys[r.key()] = struct{}{}
	}
	s.count += len(recs)
	return nil
}

// beforeWrite makes the one-time copy of a live file written by a newer
// Bridge, before this process changes it.
func (s *state) beforeWrite() error {
	if !s.newerSeen || s.guardDone {
		return nil
	}
	live := s.path(liveName)
	dst := live + ".pre-downgrade"
	if fi, err := os.Stat(dst); err == nil {
		if li, lerr := os.Stat(live); lerr == nil && li.Size() == fi.Size() {
			s.guardDone = true // an identical copy is already there
			return nil
		}
		dst += "-" + time.Now().Format("20060102-150405")
	}
	if err := copyFile(live, dst, true); err != nil {
		return fmt.Errorf("could not copy %s before writing to it: %w", liveName, err)
	}
	log.Printf("[history] %s was written by a newer Bridge; copied it to %s", liveName, filepath.Base(dst))
	s.guardDone = true
	return nil
}

func (s *state) appendLines(lines [][]byte) error {
	if err := s.beforeWrite(); err != nil {
		return err
	}
	p := s.path(liveName)
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 && !endsWithNewline(p, fi.Size()) {
		buf.WriteByte('\n') // a torn last line must not swallow the new one
	}
	for _, l := range lines {
		buf.Write(l)
		buf.WriteByte('\n')
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func endsWithNewline(p string, size int64) bool {
	f, err := os.Open(p)
	if err != nil {
		return true
	}
	defer f.Close()
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, size-1); err != nil {
		return true
	}
	return b[0] == '\n'
}

// rewrite replaces the live file with lines. Damaged lines are not carried
// over; they are kept in history.jsonl.damaged.
func (s *state) rewrite(lines, bad [][]byte) error {
	if err := s.beforeWrite(); err != nil {
		return err
	}
	if len(bad) > 0 {
		if err := appendFileSync(s.path(liveName+".damaged"), bad); err != nil {
			return fmt.Errorf("could not keep the damaged lines: %w", err)
		}
	}
	data := bytes.Join(lines, []byte{'\n'})
	if len(lines) > 0 {
		data = append(data, '\n')
	}
	if err := config.WriteFileAtomic(s.path(liveName), data, 0600); err != nil {
		return err
	}
	s.count = len(lines)
	return nil
}

func appendFileSync(path string, lines [][]byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 && !endsWithNewline(path, fi.Size()) {
		buf.WriteByte('\n')
	}
	for _, l := range lines {
		buf.Write(l)
		buf.WriteByte('\n')
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// maybeCompact moves the oldest records to the archive once the live file is
// MaxRecords+compactSlack long. Failure is logged; nothing is dropped.
func (s *state) maybeCompact() {
	if s.legacy || s.count <= MaxRecords+compactSlack {
		return
	}
	if err := s.compact(); err != nil {
		log.Printf("[history] could not archive old prints: %v", err)
	}
}

func (s *state) compact() error {
	lines, infos, bad, err := readLines(s.path(liveName))
	if err != nil {
		return err
	}
	n := len(lines) - MaxRecords
	if n <= 0 {
		return nil
	}
	idx := make([]int, len(lines))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return infos[idx[a]].sortKey() < infos[idx[b]].sortKey() })
	old := make(map[int]bool, n)
	for _, i := range idx[:n] {
		old[i] = true
	}
	byYear := map[string][][]byte{}
	kept := make([][]byte, 0, MaxRecords)
	for i, l := range lines {
		if !old[i] {
			kept = append(kept, l)
			continue
		}
		y := "unknown"
		if k := infos[i].sortKey(); k > 0 {
			y = strconv.Itoa(time.Unix(k, 0).UTC().Year())
		}
		byYear[y] = append(byYear[y], l)
	}
	for y, ls := range byYear {
		if err := appendFileSync(s.path("history-archive-"+y+".jsonl"), ls); err != nil {
			return err
		}
	}
	if err := s.rewrite(kept, bad); err != nil {
		return err
	}
	log.Printf("[history] moved %d old print(s) to history-archive files", n)
	return nil
}

// ── reading for the API ───────────────────────────────────────────────────

func (s *state) loadAll() ([]Record, error) {
	if s.legacy {
		recs, err := readArray(s.path(legacyName), false)
		if os.IsNotExist(err) {
			return []Record{}, nil
		}
		if err != nil {
			return nil, err
		}
		return recs, nil
	}
	out := []Record{}
	f, err := os.Open(s.path(liveName))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	f.Close()
	err = scanLines(s.path(liveName), func(line []byte, _ lineInfo, ok bool) {
		if !ok {
			return
		}
		var r Record
		if json.Unmarshal(line, &r) == nil {
			out = append(out, r)
		}
	})
	return out, err
}

// liteView returns the records without samples, in file order, and the
// indexes newest first. It is cached until the file changes.
func (s *state) liteView() ([]Record, []int, error) {
	var recs []Record
	if s.legacy {
		all, err := s.loadAll()
		if err != nil {
			return nil, nil, err
		}
		for _, r := range all {
			r.SampleCount = len(r.TempSamples)
			r.TempSamples = nil
			recs = append(recs, r)
		}
		return recs, newestFirst(recs), nil
	}
	fi, err := os.Stat(s.path(liveName))
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if c := s.lite; c != nil && c.size == fi.Size() && c.mtime.Equal(fi.ModTime()) {
		return c.recs, c.order, nil
	}
	err = scanLines(s.path(liveName), func(line []byte, _ lineInfo, ok bool) {
		if !ok {
			return
		}
		var lr struct {
			Record
			TempSamples []struct{} `json:"temp_samples"` // shadows Record's: counted, not kept
		}
		if json.Unmarshal(line, &lr) == nil {
			r := lr.Record
			r.TempSamples = nil
			r.SampleCount = len(lr.TempSamples)
			recs = append(recs, r)
		}
	})
	if err != nil {
		return nil, nil, err
	}
	order := newestFirst(recs)
	s.lite = &liteCache{size: fi.Size(), mtime: fi.ModTime(), recs: recs, order: order}
	return recs, order, nil
}

func newestFirst(recs []Record) []int {
	idx := make([]int, len(recs))
	for i := range idx {
		idx[i] = len(recs) - 1 - i // later in the file wins a tie
	}
	key := func(r Record) int64 {
		if r.EndTime > 0 {
			return r.EndTime
		}
		return r.StartTime
	}
	sort.SliceStable(idx, func(a, b int) bool { return key(recs[idx[a]]) > key(recs[idx[b]]) })
	return idx
}

func (s *state) page(offset, limit int, printer string) ([]Record, int, error) {
	recs, order, err := s.liteView()
	if err != nil {
		return nil, 0, err
	}
	out := []Record{}
	total := 0
	for _, i := range order {
		if printer != "" && recs[i].PrinterName != printer {
			continue
		}
		if total >= offset && (limit <= 0 || len(out) < limit) {
			out = append(out, recs[i])
		}
		total++
	}
	return out, total, nil
}

func (s *state) samples(printer string, start int64) ([]TempSample, error) {
	if s.legacy {
		all, err := s.loadAll()
		if err != nil {
			return nil, err
		}
		for _, r := range all {
			if r.PrinterName == printer && r.StartTime == start {
				return orEmpty(r.TempSamples), nil
			}
		}
		return nil, ErrNotFound
	}
	var found []byte
	err := scanLines(s.path(liveName), func(line []byte, info lineInfo, ok bool) {
		if ok && found == nil && info.PrinterName == printer && info.StartTime == start {
			found = bytes.Clone(line)
		}
	})
	if os.IsNotExist(err) || (err == nil && found == nil) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(found, &r); err != nil {
		return nil, err
	}
	return orEmpty(r.TempSamples), nil
}

func orEmpty(s []TempSample) []TempSample {
	if s == nil {
		return []TempSample{}
	}
	return s
}

// setNote edits the note on the first record for printer that started at
// start, keeping every other field of that line (also ones a newer Bridge
// added), and rewrites the file atomically.
func (s *state) setNote(printer string, start int64, note string) error {
	if s.legacy {
		return s.legacySetNote(printer, start, note)
	}
	lines, infos, bad, err := readLines(s.path(liveName))
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	for i, info := range infos {
		if info.PrinterName != printer || info.StartTime != start {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(lines[i], &m); err != nil {
			return err
		}
		if note == "" {
			delete(m, "note")
		} else {
			b, _ := json.Marshal(note)
			m["note"] = b
		}
		nl, err := json.Marshal(m)
		if err != nil {
			return err
		}
		lines[i] = nl
		return s.rewrite(lines, bad)
	}
	return ErrNotFound
}

// ── legacy mode: history.json is the store ────────────────────────────────

func (s *state) legacyLoad() ([]Record, error) {
	p := s.path(legacyName)
	recs, err := readArray(p, false)
	if err == nil || os.IsNotExist(err) {
		return recs, nil
	}
	if errors.Is(err, ErrCorrupt) {
		backup, berr := backupCorrupt(p)
		if berr != nil {
			return nil, fmt.Errorf("history failed to load (%v) and could not be backed up: %w", err, berr)
		}
		log.Printf("[history] %s failed to load (%v); copied to %s, continuing with %d record(s)", legacyName, err, filepath.Base(backup), len(recs))
		return recs, nil
	}
	return nil, err
}

func (s *state) legacySave(recs []Record) error {
	data, err := json.Marshal(recs)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(s.path(legacyName), data, 0600)
}

func (s *state) legacyAppend(add []Record) error {
	recs, err := s.legacyLoad()
	if err != nil {
		return err
	}
	have := map[recKey]struct{}{}
	for _, r := range recs {
		have[r.key()] = struct{}{}
	}
	for _, r := range add {
		if _, ok := have[r.key()]; !ok {
			recs = append(recs, r)
		}
	}
	return s.legacySave(recs)
}

func (s *state) legacySetNote(printer string, start int64, note string) error {
	recs, err := s.legacyLoad()
	if err != nil {
		return err
	}
	for i := range recs {
		if recs[i].PrinterName == printer && recs[i].StartTime == start {
			recs[i].Note = note
			return s.legacySave(recs)
		}
	}
	return ErrNotFound
}
