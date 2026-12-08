package history

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
)

// RecoverOld merges every history.json.corrupt-* file in the data folder, and
// the history-*.json copies in its backups folder, into the history. Records
// already there (same printer, start and end) are skipped. The source files
// are only read: never changed, renamed or deleted. It returns how many records
// were added and the files it read. Listeners are not told about recovered
// prints.
func RecoverOld() (added int, sources []string, err error) {
	mu.Lock()
	defer mu.Unlock()
	s, err := ensure()
	if err != nil {
		return 0, nil, err
	}
	var files []string
	for _, pat := range []string{
		filepath.Join(s.dir, legacyName+".corrupt-*"),
		filepath.Join(s.dir, "backups", "history-*.json"),
	} {
		m, _ := filepath.Glob(pat)
		sort.Strings(m)
		files = append(files, m...)
	}
	var add []Record
	var errs []error
	seen := map[recKey]struct{}{}
	for _, f := range files {
		recs, rerr := readArray(f, true)
		if rerr != nil && !errors.Is(rerr, ErrCorrupt) {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(f), rerr))
			continue
		}
		sources = append(sources, f)
		for _, r := range recs {
			k := r.key()
			if _, ok := s.keys[k]; ok {
				continue
			}
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			add = append(add, r)
		}
	}
	if len(add) > 0 {
		if werr := s.write(add); werr != nil {
			return 0, sources, werr
		}
		s.maybeCompact()
		log.Printf("[history] recovered %d print(s) from %d old file(s)", len(add), len(sources))
	}
	return len(add), sources, errors.Join(errs...)
}
