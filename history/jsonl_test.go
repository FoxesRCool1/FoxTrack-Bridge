package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/version"
)

// ── helpers ───────────────────────────────────────────────────────────────

func historyPath() string { return filepath.Join(config.ConfigDir(), "history.json") }
func livePath() string    { return filepath.Join(config.ConfigDir(), "history.jsonl") }

// newDir points the data folder at a fresh temp folder.
func newDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv(config.DataDirEnv, d)
	return d
}

// restart forgets the open store, as a new process would start without it.
func restart() {
	mu.Lock()
	st = nil
	mu.Unlock()
}

func writeLive(t *testing.T, recs []Record) {
	t.Helper()
	if err := os.MkdirAll(config.ConfigDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(livePath(), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeArray(t *testing.T, path string, recs []Record, indent bool) []byte {
	t.Helper()
	var data []byte
	var err error
	if indent {
		data, err = json.MarshalIndent(recs, "", "  ")
	} else {
		data, err = json.Marshal(recs)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func rec(printer string, start int64) Record {
	return Record{PrinterName: printer, FileName: fmt.Sprintf("f%d.gcode", start), StartTime: start, EndTime: start + 100, Duration: 100, Result: "finished"}
}

func liveLines(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(livePath())
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func fastRetry(t *testing.T) {
	t.Helper()
	mu.Lock()
	prevBase, prevMax := retryBase, retryMax
	retryBase, retryMax = 10*time.Millisecond, 20*time.Millisecond
	mu.Unlock()
	t.Cleanup(func() {
		restart()
		mu.Lock()
		retryBase, retryMax = prevBase, prevMax
		mu.Unlock()
	})
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ── migration ─────────────────────────────────────────────────────────────

// A compact history.json with notes and full 1440-sample records migrates:
// every record and note is kept, samples are thinned in the new file only.
func TestMigrate_CompactWithNotesAndSamples(t *testing.T) {
	newDir(t)
	var recs []Record
	for i := 0; i < 5; i++ {
		r := rec("Fox", int64(1000+i*1000))
		r.Note = fmt.Sprintf("note %d", i)
		r.TempSamples = minuteSamples(1440)
		recs = append(recs, r)
	}
	orig := writeArray(t, historyPath(), recs, false)

	got, err := Load()
	if err != nil || len(got) != 5 {
		t.Fatalf("Load = %d records, %v", len(got), err)
	}
	for i, r := range got {
		if r.Note != fmt.Sprintf("note %d", i) {
			t.Errorf("record %d note = %q", i, r.Note)
		}
		if len(r.TempSamples) != MaxStoredTempSamples {
			t.Errorf("record %d has %d samples, want %d", i, len(r.TempSamples), MaxStoredTempSamples)
		}
	}
	if _, err := os.Stat(livePath()); err != nil {
		t.Fatalf("history.jsonl missing: %v", err)
	}
	if _, err := os.Stat(livePath() + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("the temp file is still there: %v", err)
	}
	if now, _ := os.ReadFile(historyPath()); !bytes.Equal(now, orig) {
		t.Error("history.json was changed")
	}
}

// A crash during migration leaves history.jsonl.tmp. It is ignored and
// rebuilt, and nothing half-written is used.
func TestMigrate_StaleTempIsIgnored(t *testing.T) {
	newDir(t)
	writeArray(t, historyPath(), []Record{rec("Fox", 100), rec("Fox", 300)}, true)
	if err := os.WriteFile(livePath()+".tmp", []byte(`{"printer_name":"Gho`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil || len(got) != 2 {
		t.Fatalf("Load = %d records, %v", len(got), err)
	}
	if _, err := os.Stat(livePath() + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("the stale temp file was not cleared: %v", err)
	}
}

// When the rewritten file does not hold every record, it is not used: history.json
// stays the history, and the next start migrates again.
func TestMigrate_CountMismatchKeepsHistoryJSON(t *testing.T) {
	newDir(t)
	orig := writeArray(t, historyPath(), []Record{rec("Fox", 100), rec("Fox", 300), rec("Fox", 500)}, false)
	migrateHook = func(tmp string) {
		data, _ := os.ReadFile(tmp)
		lines := bytes.SplitAfter(data, []byte("\n"))
		os.WriteFile(tmp, bytes.Join(lines[:2], nil), 0o600) // drop records
	}
	t.Cleanup(func() { migrateHook = nil })

	got, err := Load()
	if err != nil || len(got) != 3 {
		t.Fatalf("Load = %d records, %v; want the 3 from history.json", len(got), err)
	}
	if _, err := os.Stat(livePath()); !os.IsNotExist(err) {
		t.Fatalf("history.jsonl must not exist after a failed migration: %v", err)
	}
	if _, err := os.Stat(livePath() + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("the bad temp file is still there: %v", err)
	}
	// Writes keep going to history.json meanwhile.
	if err := Append(rec("Fox", 700)); err != nil {
		t.Fatal(err)
	}
	if got, _ := Load(); len(got) != 4 {
		t.Fatalf("after Append: %d records, want 4", len(got))
	}
	if now, _ := os.ReadFile(historyPath()); bytes.Equal(now, orig) {
		t.Error("the append did not reach history.json")
	}

	migrateHook = nil
	restart()
	got, err = Load()
	if err != nil || len(got) != 4 {
		t.Fatalf("after restart: %d records, %v", len(got), err)
	}
	if _, err := os.Stat(livePath()); err != nil {
		t.Errorf("history.jsonl should exist after the second try: %v", err)
	}
}

// ── damaged lines ─────────────────────────────────────────────────────────

func TestLoad_TornLastLineIsSkippedAndAppendIsIntact(t *testing.T) {
	newDir(t)
	writeLive(t, []Record{rec("Fox", 100), rec("Fox", 300)})
	f, err := os.OpenFile(livePath(), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"printer_name":"Fox","file_name":"to`) // no newline: the process died here
	f.Close()

	got, err := Load()
	if err != nil || len(got) != 2 {
		t.Fatalf("Load = %d records, %v; want the 2 good ones", len(got), err)
	}
	if err := Append(rec("Fox", 500)); err != nil {
		t.Fatal(err)
	}
	got, err = Load()
	if err != nil || len(got) != 3 || got[2].StartTime != 500 {
		t.Fatalf("after Append: %+v, %v", got, err)
	}

	// A rewrite keeps the damaged line in a side file.
	if _, err := SetNote("Fox", 100, "x"); err != nil {
		t.Fatal(err)
	}
	dmg, err := os.ReadFile(livePath() + ".damaged")
	if err != nil || !strings.Contains(string(dmg), `"file_name":"to`) {
		t.Fatalf("damaged line not kept: %q, %v", dmg, err)
	}
	if got, _ := Load(); len(got) != 3 {
		t.Fatalf("after SetNote: %d records, want 3", len(got))
	}
}

// ── downgrade and re-import ───────────────────────────────────────────────

// An older Bridge keeps appending to history.json; on start those prints are
// imported once, without duplicates.
func TestImport_FromHistoryJSONAfterDowngrade(t *testing.T) {
	newDir(t)
	a, b := rec("Fox", 100), rec("Fox", 300)
	writeArray(t, historyPath(), []Record{a, b}, true)
	if got, _ := Load(); len(got) != 2 {
		t.Fatalf("after migration: %d records", len(got))
	}
	if err := Append(rec("Fox", 500)); err != nil { // written by this build
		t.Fatal(err)
	}
	// The older build appends its own print to history.json (the old file
	// also still has a and b).
	c := rec("Klippy", 700)
	writeArray(t, historyPath(), []Record{a, b, c}, true)

	restart()
	got, err := Load()
	if err != nil || len(got) != 4 {
		t.Fatalf("after restart: %d records, %v; want 4", len(got), err)
	}
	if got[3].PrinterName != "Klippy" {
		t.Errorf("imported record = %+v", got[3])
	}
	restart()
	if got, _ := Load(); len(got) != 4 {
		t.Fatalf("a second restart added records: %d", len(got))
	}
	if len(liveLines(t)) != 4 {
		t.Errorf("lines in history.jsonl = %d, want 4", len(liveLines(t)))
	}
}

// ── cap and archive ───────────────────────────────────────────────────────

func TestCompact_ArchivesOldestAndKeepsEveryRecord(t *testing.T) {
	d := newDir(t)
	total := MaxRecords + compactSlack
	recs := make([]Record, total)
	base := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC).Unix()
	for i := range recs {
		start := base + int64(i)*86400/4 // four prints a day: crosses into 2024
		recs[i] = rec("Fox", start)
	}
	writeLive(t, recs)
	// At the limit nothing moves.
	if got, _ := Load(); len(got) != total {
		t.Fatalf("Load = %d, want %d", len(got), total)
	}
	if m, _ := filepath.Glob(filepath.Join(d, "history-archive-*.jsonl")); len(m) != 0 {
		t.Fatalf("archived too early: %v", m)
	}
	if err := Append(rec("Fox", base+int64(total)*86400/4)); err != nil {
		t.Fatal(err)
	}
	live, err := Load()
	if err != nil || len(live) != MaxRecords {
		t.Fatalf("live = %d records, %v; want %d", len(live), err, MaxRecords)
	}
	archives, _ := filepath.Glob(filepath.Join(d, "history-archive-*.jsonl"))
	if len(archives) == 0 {
		t.Fatal("no archive file")
	}
	keys := map[recKey]int{}
	for _, r := range live {
		keys[r.key()]++
	}
	archived := 0
	for _, a := range archives {
		year := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(a), "history-archive-"), ".jsonl")
		if err := scanLines(a, func(_ []byte, info lineInfo, ok bool) {
			if !ok {
				t.Error("bad archive line")
			}
			if y := time.Unix(info.EndTime, 0).UTC().Format("2006"); y != year {
				t.Errorf("record ending %d is in the %s archive", info.EndTime, year)
			}
			keys[info.key()]++
			archived++
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(keys) != total+1 || archived != total+1-MaxRecords {
		t.Fatalf("distinct records = %d (want %d), archived = %d (want %d)", len(keys), total+1, archived, total+1-MaxRecords)
	}
	for k, n := range keys {
		if n != 1 {
			t.Fatalf("record %+v appears %d times", k, n)
		}
	}
	// The newest are the ones kept.
	if live[len(live)-1].StartTime != base+int64(total)*86400/4 {
		t.Error("the newest record is not live")
	}
	// An older build's history.json still holding archived prints does not bring them back.
	writeArray(t, historyPath(), recs, false)
	restart()
	if got, _ := Load(); len(got) != MaxRecords {
		t.Fatalf("archived records came back from history.json: %d live", len(got))
	}
}

// ── pending, retry, listeners ─────────────────────────────────────────────

func TestAppend_FailedWriteIsKeptRetriedAndNotifiesOnce(t *testing.T) {
	d := newDir(t)
	fastRetry(t)
	var calls atomic.Int32
	OnAppend(func(r Record) {
		if r.PrinterName == "retry-printer" {
			calls.Add(1)
		}
	})
	// A folder where the file belongs makes every write fail.
	if err := os.MkdirAll(filepath.Join(d, "history.jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Append(rec("retry-printer", 100)); err == nil {
		t.Fatal("Append reported success with nowhere to write")
	}
	if PendingCount() != 1 {
		t.Fatalf("PendingCount = %d, want 1", PendingCount())
	}
	data, err := os.ReadFile(filepath.Join(d, "pending-history.json"))
	if err != nil || !strings.Contains(string(data), "retry-printer") {
		t.Fatalf("pending-history.json = %q, %v", data, err)
	}
	waitFor(t, "the listener", func() bool { return calls.Load() == 1 })

	if err := Append(rec("retry-printer", 100)); err != nil { // the same print again
		t.Fatalf("a duplicate of a pending print: %v", err)
	}
	if PendingCount() != 1 {
		t.Fatalf("a duplicate was queued: %d", PendingCount())
	}

	if err := os.Remove(filepath.Join(d, "history.jsonl")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the retry", func() bool { return PendingCount() == 0 })
	got, err := Load()
	if err != nil || len(got) != 1 || got[0].PrinterName != "retry-printer" {
		t.Fatalf("Load = %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(d, "pending-history.json")); !os.IsNotExist(err) {
		t.Errorf("pending-history.json should be gone: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Fatalf("listener ran %d times, want exactly 1", n)
	}
}

// A pending print left by a crash is read at the next start and saved.
func TestPending_ResumesAfterRestart(t *testing.T) {
	d := newDir(t)
	fastRetry(t)
	r := rec("Fox", 100)
	r.WrittenBy = version.AppVersion
	data, _ := json.Marshal([]Record{r})
	os.WriteFile(filepath.Join(d, "pending-history.json"), data, 0o600)
	Init()
	waitFor(t, "the pending print to be saved", func() bool { return PendingCount() == 0 })
	if got, _ := Load(); len(got) != 1 {
		t.Fatalf("Load = %d records, want 1", len(got))
	}
}

func TestListenerPanicDoesNotCrash(t *testing.T) {
	newDir(t)
	var ran atomic.Int32
	OnAppend(func(r Record) {
		if r.PrinterName == "panic-printer" {
			ran.Add(1)
			panic("listener bug")
		}
	})
	if err := Append(rec("panic-printer", 100)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the listener", func() bool { return ran.Load() == 1 })
	time.Sleep(20 * time.Millisecond) // the process is still here
	if got, _ := Load(); len(got) != 1 {
		t.Fatalf("Load = %d, want 1", len(got))
	}
}

func TestAppend_DuplicateIsNotAddedOrNotifiedTwice(t *testing.T) {
	newDir(t)
	var calls atomic.Int32
	OnAppend(func(r Record) {
		if r.PrinterName == "dup-printer" {
			calls.Add(1)
		}
	})
	for i := 0; i < 3; i++ {
		if err := Append(rec("dup-printer", 100)); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the listener", func() bool { return calls.Load() >= 1 })
	time.Sleep(30 * time.Millisecond)
	if calls.Load() != 1 {
		t.Errorf("listener ran %d times, want 1", calls.Load())
	}
	if got, _ := Load(); len(got) != 1 {
		t.Errorf("Load = %d records, want 1", len(got))
	}
}

// ── recover ───────────────────────────────────────────────────────────────

func TestRecoverOld_MergesWithoutDuplicatesAndKeepsSources(t *testing.T) {
	d := newDir(t)
	a, b, c, e := rec("Fox", 100), rec("Fox", 300), rec("Klippy", 500), rec("Klippy", 900)
	writeLive(t, []Record{a})
	corrupt1 := filepath.Join(d, "history.json.corrupt-20240101-000000")
	corrupt2 := filepath.Join(d, "history.json.corrupt-20240202-000000")
	data1 := writeArray(t, corrupt1, []Record{a, b}, true)
	// A damaged array: the records before the damage are read.
	full, _ := json.Marshal([]Record{c, e})
	data2 := full[:len(full)-30]
	os.WriteFile(corrupt2, data2, 0o600)
	backup := filepath.Join(d, "backups", "history-2024-03-03.json")
	data3 := writeArray(t, backup, []Record{b, e}, false)

	added, sources, err := RecoverOld()
	if err != nil {
		t.Fatal(err)
	}
	if added != 3 || len(sources) != 3 {
		t.Fatalf("added = %d, sources = %v; want 3 and 3 files", added, sources)
	}
	got, _ := Load()
	if len(got) != 4 {
		t.Fatalf("Load = %d records, want 4", len(got))
	}
	seen := map[recKey]bool{}
	for _, r := range got {
		if seen[r.key()] {
			t.Errorf("duplicate %+v", r.key())
		}
		seen[r.key()] = true
	}
	for p, want := range map[string][]byte{corrupt1: data1, corrupt2: data2, backup: data3} {
		if now, err := os.ReadFile(p); err != nil || !bytes.Equal(now, want) {
			t.Errorf("source %s changed or gone: %v", filepath.Base(p), err)
		}
	}
	added, _, err = RecoverOld()
	if err != nil || added != 0 {
		t.Fatalf("second run: added = %d, err = %v; want 0", added, err)
	}
}

// ── newer-version guard ───────────────────────────────────────────────────

func TestPreDowngradeCopy(t *testing.T) {
	d := newDir(t)
	prev := version.AppVersion
	version.AppVersion = "2.7.0"
	t.Cleanup(func() { version.AppVersion = prev })

	newer := rec("Fox", 100)
	newer.WrittenBy = "9.0.0"
	writeLive(t, []Record{newer})
	orig, _ := os.ReadFile(livePath())

	if err := Append(rec("Fox", 300)); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(d, "history.jsonl.pre-downgrade")
	got, err := os.ReadFile(copyPath)
	if err != nil || !bytes.Equal(got, orig) {
		t.Fatalf("pre-downgrade copy = %q, %v; want the original file", got, err)
	}
	// A second write in the same run does not copy again.
	if err := Append(rec("Fox", 500)); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(copyPath + "*"); len(m) != 1 {
		t.Fatalf("copies = %v, want 1", m)
	}
	// A later run never overwrites the first copy.
	restart()
	if err := Append(rec("Fox", 700)); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(copyPath); !bytes.Equal(again, orig) {
		t.Error("the first pre-downgrade copy was overwritten")
	}
	if m, _ := filepath.Glob(copyPath + "-*"); len(m) != 1 {
		t.Fatalf("timestamped copies = %v, want 1", m)
	}
}

func TestNoPreDowngradeCopyForOlderOrEqualLines(t *testing.T) {
	d := newDir(t)
	prev := version.AppVersion
	version.AppVersion = "2.7.0"
	t.Cleanup(func() { version.AppVersion = prev })
	r := rec("Fox", 100)
	r.WrittenBy = "2.7.0"
	writeLive(t, []Record{r})
	if err := Append(rec("Fox", 300)); err != nil {
		t.Fatal(err)
	}
	if m, _ := filepath.Glob(filepath.Join(d, "history.jsonl.pre-downgrade*")); len(m) != 0 {
		t.Fatalf("unexpected copy: %v", m)
	}
}

// ── SetNote, Page, Samples ────────────────────────────────────────────────

// A note edit keeps fields this build does not know (written by a newer one).
func TestSetNote_KeepsUnknownFields(t *testing.T) {
	newDir(t)
	if err := os.MkdirAll(config.ConfigDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"printer_name":"Fox","start_time":100,"end_time":200,"result":"finished","written_by":"1.0.0","future_field":{"a":[1,2]}}` + "\n"
	os.WriteFile(livePath(), []byte(line), 0o600)
	if _, err := SetNote("Fox", 100, "hi"); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(liveLines(t)[0]), &m); err != nil {
		t.Fatal(err)
	}
	if m["note"] != "hi" || m["future_field"] == nil {
		t.Fatalf("line = %v", m)
	}
	if _, err := SetNote("Fox", 100, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(liveLines(t)[0], `"note"`) {
		t.Error("an empty note should be removed")
	}
}

func TestPage_NewestFirstWithoutSamples(t *testing.T) {
	newDir(t)
	var recs []Record
	for i := 0; i < 250; i++ {
		p := "Fox"
		if i%5 == 0 {
			p = "Klippy"
		}
		r := rec(p, int64(1000+i*10))
		if i%2 == 0 {
			r.TempSamples = minuteSamples(30)
		}
		recs = append(recs, r)
	}
	// An older print added last (a recovered one) still sorts by its time.
	recs = append(recs, rec("Fox", 5))
	writeLive(t, recs)

	page, total, err := Page(0, 100, "")
	if err != nil || total != 251 || len(page) != 100 {
		t.Fatalf("Page = %d records, total %d, %v", len(page), total, err)
	}
	if page[0].StartTime != int64(1000+249*10) || page[1].StartTime != int64(1000+248*10) {
		t.Errorf("not newest first: %d, %d", page[0].StartTime, page[1].StartTime)
	}
	for _, r := range page {
		if len(r.TempSamples) != 0 {
			t.Fatal("a page carries samples")
		}
	}
	if page[1].SampleCount != 30 || page[0].SampleCount != 0 {
		t.Errorf("sample counts = %d, %d", page[1].SampleCount, page[0].SampleCount)
	}
	last, _, _ := Page(250, 100, "")
	if len(last) != 1 || last[0].StartTime != 5 {
		t.Fatalf("last page = %+v", last)
	}
	if none, total, _ := Page(900, 10, ""); len(none) != 0 || total != 251 {
		t.Errorf("past the end: %d records, total %d", len(none), total)
	}
	k, total, _ := Page(0, 1000, "Klippy")
	if total != 50 || len(k) != 50 {
		t.Fatalf("Klippy: %d records, total %d", len(k), total)
	}
	// A new print shows up (the cache follows the file).
	if err := Append(rec("Klippy", 9999)); err != nil {
		t.Fatal(err)
	}
	if k, total, _ = Page(0, 1, "Klippy"); total != 51 || k[0].StartTime != 9999 {
		t.Errorf("after Append: %+v, total %d", k, total)
	}
}

func TestSamples(t *testing.T) {
	newDir(t)
	r := rec("Fox", 100)
	r.TempSamples = minuteSamples(12)
	writeLive(t, []Record{r, rec("Fox", 300)})
	got, err := Samples("Fox", 100)
	if err != nil || len(got) != 12 {
		t.Fatalf("Samples = %d, %v", len(got), err)
	}
	if got, err := Samples("Fox", 300); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("a record with no samples = %v, %v; want an empty list", got, err)
	}
	if _, err := Samples("Fox", 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown record: %v", err)
	}
	if _, err := Samples("Other", 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown printer: %v", err)
	}
}
