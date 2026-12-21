package main

import (
	"errors"
	"log"
	"sync/atomic"

	"foxtrack-bridge/config"
)

// Every change to the stored config goes through the helpers in this file, so
// there is one place that takes configMutex, builds the next config from a
// copy, saves it, and notes whether the disk accepted it. A handler supplies
// only what changes.
//
// Which helper:
//   - mutateConfig: the change is refused when the file cannot be written, and
//     the stored config stays as it was (the save runs under the lock).
//   - editConfig / changeConfig: the change is active as soon as it is made,
//     and a failed save is reported next to it (ConfigChange.SaveErr) while the
//     in-memory change stays, so a read-only config.json does not block every
//     setting. The save runs after the lock is released; configs carry a
//     generation (config.Clone), so saves still land in order.
//   - changeConfigStrict: like changeConfig but refused on a failed save, for a
//     replacement that must not be half-applied (an import).

// errNoConfigChange is returned by a change function that found nothing to do.
// The helpers then save nothing and return a zero ConfigChange with a nil error.
var errNoConfigChange = errors.New("config unchanged")

// configRefusal is an error a change function returns when it refuses the
// request, carrying the HTTP status and the message to answer with.
type configRefusal struct {
	status int
	msg    string
}

func (e *configRefusal) Error() string { return e.msg }

// ConfigChange describes one applied change. Saved is nil when the change
// function reported errNoConfigChange.
type ConfigChange struct {
	Old   *config.Config // the stored config before the change; never edited
	Saved *config.Config // the new config's snapshot, safe to read unlocked
	// SaveErr is why the file was not written. After changeConfig and
	// editConfig the change is still active; after changeConfigStrict it was
	// not applied.
	SaveErr error
}

// changeConfig replaces the stored config with what fn returns. fn gets the
// stored config, which it must not edit (return a new config, or a clone).
// An error from fn refuses the change and leaves everything as it was.
func changeConfig(fn func(old *config.Config) (*config.Config, error)) (ConfigChange, error) {
	return commitConfig(false, fn)
}

// changeConfigStrict is changeConfig, except that a failed save leaves the
// stored config as it was and is reported in ConfigChange.SaveErr.
func changeConfigStrict(fn func(old *config.Config) (*config.Config, error)) (ConfigChange, error) {
	return commitConfig(true, fn)
}

// editConfig runs fn on a copy of the stored config and swaps the copy in. The
// stored config is never edited in place: other goroutines read it after
// releasing the lock.
func editConfig(fn func(next *config.Config) error) (ConfigChange, error) {
	return commitConfig(false, cloneThen(fn))
}

// mutateConfig changes the stored config under the lock and writes it. fn
// works on a copy: it may refuse by returning an error, and a failed save
// both leave the stored config as it was. The save runs under the lock so two
// changes cannot overwrite each other.
func mutateConfig(fn func(c *config.Config) error) error {
	ch, err := commitConfig(true, cloneThen(fn))
	if err != nil {
		if errors.Is(err, errNoConfigChange) {
			return nil
		}
		return err
	}
	return ch.SaveErr
}

func cloneThen(fn func(next *config.Config) error) func(old *config.Config) (*config.Config, error) {
	return func(old *config.Config) (*config.Config, error) {
		next := old.Clone()
		if err := fn(next); err != nil {
			return nil, err
		}
		return next, nil
	}
}

func commitConfig(strict bool, fn func(old *config.Config) (*config.Config, error)) (ConfigChange, error) {
	var ch ConfigChange
	err := func() error {
		configMutex.Lock()
		defer configMutex.Unlock()
		old := configStore
		next, err := fn(old)
		if err != nil {
			return err
		}
		ch.Old, ch.Saved = old, next.Clone()
		if strict {
			ch.SaveErr = saveConfigTracked(ch.Saved)
			if ch.SaveErr == nil {
				configStore = next
			}
			return nil
		}
		configStore = next
		return nil
	}()
	if err != nil {
		if errors.Is(err, errNoConfigChange) {
			return ConfigChange{}, nil
		}
		return ConfigChange{}, err
	}
	if !strict {
		ch.SaveErr = saveConfigTracked(ch.Saved)
	}
	return ch, nil
}

// settingsNotSaved is set while the last save failed because the settings file
// or its folder is read-only, and cleared by the next save that works. The
// dashboard shows a banner while it is set (GET /api/config).
var settingsNotSaved atomic.Bool

// saveConfigTracked writes cfg and keeps settingsNotSaved up to date.
func saveConfigTracked(cfg *config.Config) error {
	err := config.SaveConfig(cfg)
	noteSaveResult(err)
	return err
}

func noteSaveResult(err error) {
	switch {
	case err == nil:
		settingsNotSaved.Store(false)
	case config.IsReadOnlyErr(err):
		if !settingsNotSaved.Swap(true) {
			log.Printf("WARNING: settings are not being saved: the settings file or its folder is read-only (%v). Changes are lost when the Bridge restarts.", err)
		}
	}
}
