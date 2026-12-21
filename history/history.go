package history

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"

	"foxtrack-bridge/internal/safego"
	"foxtrack-bridge/version"
)

// TempSample holds a single temperature reading taken during a print.
type TempSample struct {
	T          int64   `json:"t"` // seconds elapsed since print start
	NozzleTemp float64 `json:"nozzle_temp"`
	BedTemp    float64 `json:"bed_temp"`
}

// Record captures a single completed print job.
type Record struct {
	PrinterName string       `json:"printer_name"`
	FileName    string       `json:"file_name"`
	NozzleTemp  float64      `json:"nozzle_temp"`
	BedTemp     float64      `json:"bed_temp"`
	StartTime   int64        `json:"start_time"` // Unix seconds
	EndTime     int64        `json:"end_time"`
	Duration    int64        `json:"duration"` // seconds
	Result      string       `json:"result"`   // "finished" | "cancelled" | "error"
	TempSamples []TempSample `json:"temp_samples,omitempty"`
	// Optional and additive: records written before v2.6 have none of these.
	PercentAtEnd int           `json:"percent_at_end,omitempty"`
	FilamentMM   float64       `json:"filament_mm,omitempty"` // Klipper and OctoPrint report length
	Filaments    []FilamentUse `json:"filaments,omitempty"`   // Bambu AMS and external spool
	EnergyWh     *float64      `json:"energy_wh,omitempty"`   // from the printer's smart plug
	Note         string        `json:"note,omitempty"`        // free-form user note
	// WrittenBy is the Bridge version that wrote the line to history.jsonl.
	// Records from before v2.7 have none.
	WrittenBy string `json:"written_by,omitempty"`
	// SampleCount is set only on records returned by Page, which leaves out
	// TempSamples; it is never stored.
	SampleCount int `json:"sample_count,omitempty"`
}

// FilamentUse is one spool's share of a print. Grams is estimated from the
// spool's remain percentage and weight, so it is 0 when either is unknown.
type FilamentUse struct {
	Slot     int     `json:"slot"`
	Material string  `json:"material,omitempty"`
	Color    string  `json:"color,omitempty"`
	TagUID   string  `json:"tag_uid,omitempty"`
	Grams    float64 `json:"grams,omitempty"`
}

// TotalGrams adds up the estimated grams over every spool.
func (r Record) TotalGrams() float64 {
	var g float64
	for _, f := range r.Filaments {
		g += f.Grams
	}
	return g
}

var (
	listenersMu sync.Mutex
	listeners   []func(Record)
)

// OnAppend registers fn to run, on its own goroutine, after each record is
// recorded. Notifications, Spoolman and maintenance hang off this. A panic in
// fn is logged and does not stop the Bridge.
func OnAppend(fn func(Record)) {
	listenersMu.Lock()
	listeners = append(listeners, fn)
	listenersMu.Unlock()
}

func notifyAppend(r Record) {
	listenersMu.Lock()
	fns := slices.Clone(listeners)
	listenersMu.Unlock()
	for _, fn := range fns {
		safego.Go("history listener", func() { fn(r) })
	}
}

// The live store is history.jsonl: one record per line, appended and synced
// per finished print. It keeps the newest MaxRecords prints; when it grows
// past MaxRecords+compactSlack the oldest are moved to
// history-archive-<year>.jsonl and the live file is rewritten. A record keeps
// at most MaxTempSamples samples, thinned to MaxStoredTempSamples when it is
// written to the new file.
const (
	MaxRecords           = 5000
	MaxTempSamples       = 1440
	MaxStoredTempSamples = 300
)

// thinSamples returns at most limit samples picked evenly from s, always the
// first and the last, in their order. With limit or fewer it returns s as is.
func thinSamples(s []TempSample, limit int) []TempSample {
	n := len(s)
	if n <= limit || limit < 2 {
		return s
	}
	out := make([]TempSample, limit)
	for i := range out {
		out[i] = s[i*(n-1)/(limit-1)] // strictly increasing, since n > limit
	}
	return out
}

// ErrNotFound is returned by SetNote and Samples when no record matches.
var ErrNotFound = errors.New("no history record found")

// ErrCorrupt wraps a history file that was read but could not be parsed.
var ErrCorrupt = errors.New("history file is corrupt")

// prepare readies a new record for the file: the newest MaxTempSamples
// samples, thinned, stamped with this version.
func prepare(r *Record) {
	if n := len(r.TempSamples); n > MaxTempSamples {
		r.TempSamples = slices.Clone(r.TempSamples[n-MaxTempSamples:]) // the oldest go
	}
	r.TempSamples = thinSamples(r.TempSamples, MaxStoredTempSamples)
	r.WrittenBy = version.AppVersion
	r.SampleCount = 0
}

// Append records a finished print. The record is written to history.jsonl and
// synced. When that fails it is kept in pending-history.json and in memory and
// retried in the background until it is saved, so a print is never lost; the
// error then says so. Listeners run once per new record, even when the save
// fails, and never again on a later retry. A record already in the history
// (same printer, start and end) is not added twice.
func Append(r Record) error {
	prepare(&r)
	mu.Lock()
	s, ierr := ensure()
	if ierr == nil {
		if _, dup := s.keys[r.key()]; dup {
			mu.Unlock()
			return nil
		}
	}
	if s.hasPending(r.key()) {
		mu.Unlock()
		return nil
	}
	err := ierr
	if err == nil {
		err = s.write([]Record{r})
	}
	if err == nil {
		s.maybeCompact()
		if len(s.pending) > 0 {
			s.flushPending()
		}
		mu.Unlock()
		notifyAppend(r)
		return nil
	}
	s.addPending(r)
	mu.Unlock()
	log.Printf("[history] could not save a print (%v); kept in %s and will retry", err, pendingName)
	notifyAppend(r)
	return fmt.Errorf("history write failed, the print is kept and will be retried: %w", err)
}

// maxNoteRunes caps the length of a stored note.
const maxNoteRunes = 500

// SetNote sets the free-form note on the record for printerName that started
// at startTime (Unix seconds). The note is trimmed and cut to maxNoteRunes
// runes. It returns the stored note, or ErrNotFound when no record matches.
func SetNote(printerName string, startTime int64, note string) (string, error) {
	note = strings.TrimSpace(note)
	if runes := []rune(note); len(runes) > maxNoteRunes {
		note = string(runes[:maxNoteRunes])
	}
	mu.Lock()
	defer mu.Unlock()
	s, err := ensure()
	if err != nil {
		return "", err
	}
	if err := s.setNote(printerName, startTime, note); err != nil {
		return "", err
	}
	return note, nil
}

// Load returns the live records, oldest first, with their temperature
// samples. It returns an empty slice when there is no history yet.
func Load() ([]Record, error) {
	mu.Lock()
	defer mu.Unlock()
	s, err := ensure()
	if err != nil {
		return nil, err
	}
	return s.loadAll()
}

// ForPrinter returns all live records for the named printer.
func ForPrinter(name string) ([]Record, error) {
	all, err := Load()
	if err != nil {
		return nil, err
	}
	out := []Record{}
	for _, r := range all {
		if r.PrinterName == name {
			out = append(out, r)
		}
	}
	return out, nil
}

// Page returns one page of the live records, newest first, without
// TempSamples (SampleCount says how many there are), and the total number of
// records that match. printer "" matches every printer; limit <= 0 means no
// limit.
func Page(offset, limit int, printer string) ([]Record, int, error) {
	mu.Lock()
	defer mu.Unlock()
	s, err := ensure()
	if err != nil {
		return nil, 0, err
	}
	return s.page(offset, limit, printer)
}

// Samples returns the temperature samples of the record for printer that
// started at start, or ErrNotFound.
func Samples(printer string, start int64) ([]TempSample, error) {
	mu.Lock()
	defer mu.Unlock()
	s, err := ensure()
	if err != nil {
		return nil, err
	}
	return s.samples(printer, start)
}

// Init opens the history at startup: it migrates an old history.json,
// imports prints an older Bridge added to it and starts retrying any print
// still waiting in pending-history.json. Errors are logged; the history opens
// again on first use.
func Init() {
	mu.Lock()
	defer mu.Unlock()
	if _, err := ensure(); err != nil {
		log.Printf("[history] could not open the history: %v", err)
	}
}

// PendingCount is the number of finished prints waiting to be saved.
func PendingCount() int {
	mu.Lock()
	defer mu.Unlock()
	s, _ := ensure()
	return len(s.pending)
}
