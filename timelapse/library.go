package timelapse

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Errors the file endpoints turn into HTTP statuses.
var (
	ErrBadID    = errors.New("that is not a timelapse ID")
	ErrNotFound = errors.New("that timelapse does not exist")
)

// List returns the finished videos, newest first.
func (r *Recorder) List() []Meta { return r.listDirs(r.readDirs()) }

func (r *Recorder) listDirs(dirs []string) []Meta {
	out := []Meta{}
	seen := map[string]bool{}
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			id, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || e.IsDir() || !ValidID(id) || seen[id] {
				continue
			}
			seen[id] = true
			if m, err := r.meta(id); err == nil {
				out = append(out, m)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].End != out[j].End {
			return out[i].End > out[j].End
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// readDirs lists where finished videos are read from: the recorder's folder,
// then the older folder an earlier version stored them in.
func (r *Recorder) readDirs() []string {
	if r.fallback == "" || r.fallback == r.dir {
		return []string{r.dir}
	}
	return []string{r.dir, r.fallback}
}

// dirFor returns the folder holding id's details: the recorder's own, unless
// only the older folder has it.
func (r *Recorder) dirFor(id string) string {
	if _, err := os.Stat(filepath.Join(r.dir, id+".json")); err == nil {
		return r.dir
	}
	for _, d := range r.readDirs()[1:] {
		if _, err := os.Stat(filepath.Join(d, id+".json")); err == nil {
			return d
		}
	}
	return r.dir
}

// meta reads a video's details and checks that its video file is there.
func (r *Recorder) meta(id string) (Meta, error) {
	if !ValidID(id) {
		return Meta{}, ErrBadID
	}
	dir := r.dirFor(id)
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return Meta{}, ErrNotFound
	}
	var m Meta
	if json.Unmarshal(data, &m) != nil || (m.Format != "mp4" && m.Format != "gif") {
		return Meta{}, ErrNotFound
	}
	m.ID = id
	if _, err := os.Stat(filepath.Join(dir, id+"."+m.Format)); err != nil {
		return Meta{}, ErrNotFound
	}
	if m.Poster {
		_, err := os.Stat(filepath.Join(dir, id+".jpg"))
		m.Poster = err == nil
	}
	return m, nil
}

// Open returns the path of a video's file, or of its poster picture, and its
// details. id is checked here, so a caller may pass it straight from a URL.
func (r *Recorder) Open(id string, poster bool) (string, Meta, error) {
	m, err := r.meta(id)
	if err != nil {
		return "", Meta{}, err
	}
	if poster {
		if !m.Poster {
			return "", Meta{}, ErrNotFound
		}
		return filepath.Join(r.dirFor(id), id+".jpg"), m, nil
	}
	return filepath.Join(r.dirFor(id), id+"."+m.Format), m, nil
}

// Delete removes a video with its details and poster.
func (r *Recorder) Delete(id string) error {
	m, err := r.meta(id)
	if err != nil {
		return err
	}
	base := filepath.Join(r.dirFor(id), id)
	os.Remove(base + "." + m.Format)
	os.Remove(base + ".jpg")
	return os.Remove(base + ".json")
}

// hasVideo reports whether the video file of id is there.
func (r *Recorder) hasVideo(id string) bool {
	for _, ext := range []string{".mp4", ".gif"} {
		if _, err := os.Stat(filepath.Join(r.dir, id+ext)); err == nil {
			return true
		}
	}
	return false
}

// Cleanup deletes the videos that ended more than keepDays ago (0 keeps them
// all), half-written files left by a crash, and details or posters whose video
// is gone. It returns how many videos it deleted.
func (r *Recorder) Cleanup(keepDays int) int {
	now := r.now()
	entries, _ := os.ReadDir(r.dir)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := filepath.Ext(e.Name())
		stem := strings.TrimSuffix(e.Name(), ext)
		leftover := ext == ".part" || ((ext == ".json" || ext == ".jpg") && ValidID(stem) && !r.hasVideo(stem))
		if !leftover {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > partTTL {
			os.Remove(filepath.Join(r.dir, e.Name()))
		}
	}
	if keepDays <= 0 {
		return 0
	}
	cutoff := now.Add(-time.Duration(keepDays) * 24 * time.Hour).Unix()
	removed := 0
	for _, m := range r.listDirs([]string{r.dir}) {
		if m.End < cutoff && r.Delete(m.ID) == nil {
			removed++
		}
	}
	return removed
}
