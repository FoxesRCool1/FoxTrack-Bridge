package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/internal/instancelock"
	"foxtrack-bridge/internal/lifecycle"
)

// instanceLock is the lock this process holds. A package variable so it is
// never garbage collected (closing its file would drop the lock).
var instanceLock *instancelock.Lock

// instanceAction is what a Bridge that started should do about the data
// folder's lock.
type instanceAction int

const (
	// instanceOwn: the lock is ours; start normally.
	instanceOwn instanceAction = iota
	// instanceOpenExisting: another Bridge is running on this folder.
	instanceOpenExisting
	// instanceBlocked: the lock is held and nobody answers.
	instanceBlocked
)

// Timings for the lock decision; tests shorten them.
var (
	instanceProbeTimeout = 2 * time.Second
	instanceLockWait     = 10 * time.Second
	instanceRetryEvery   = 250 * time.Millisecond
)

// instanceDecision is the outcome of claimInstance.
type instanceDecision struct {
	Action instanceAction
	Lock   *instancelock.Lock // set for instanceOwn
	Port   int                // the other Bridge's port, for instanceOpenExisting
}

// probeBridge asks url (a Bridge's /api/version, which needs no sign-in)
// whether a Bridge answers.
func probeBridge(url string) bool {
	c := &http.Client{Timeout: instanceProbeTimeout}
	resp, err := c.Get(url)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var v struct {
		Version string `json:"version"`
	}
	return json.NewDecoder(resp.Body).Decode(&v) == nil && v.Version != ""
}

// claimInstance takes the instance lock on dir, or decides what to do when
// another process holds it. probeURL maps a port to the URL to probe. A held
// lock is retried for up to instanceLockWait, because an update restart
// leaves the old process exiting for a moment.
func claimInstance(dir string, port int, probeURL func(port int) string) (instanceDecision, error) {
	deadline := time.Now().Add(instanceLockWait)
	for {
		l, err := instancelock.Acquire(dir, port)
		if err == nil {
			return instanceDecision{Action: instanceOwn, Lock: l}, nil
		}
		if !errors.Is(err, instancelock.ErrHeld) {
			return instanceDecision{}, err
		}
		// The other Bridge may use a different port: its lock file says.
		other := instancelock.ReadInfo(dir).Port
		if other == 0 {
			other = port
		}
		if probeBridge(probeURL(other)) {
			return instanceDecision{Action: instanceOpenExisting, Port: other}, nil
		}
		if time.Now().After(deadline) {
			return instanceDecision{Action: instanceBlocked}, nil
		}
		time.Sleep(instanceRetryEvery)
	}
}

func localVersionURL(port int) string {
	return fmt.Sprintf("http://127.0.0.1:%d/api/version", port)
}

// instanceBlockedMessage is shown when the data folder is taken and nobody
// answers on the other Bridge's port.
func instanceBlockedMessage(dir string) string {
	return fmt.Sprintf("Another FoxTrack Bridge is using the data folder %s, but it is not answering. Close it and start FoxTrack Bridge again. To run two Bridges, give each its own folder with --data-dir and its own --port. See the README.", dir)
}

// registerInstanceLockHooks lets an update restart hand the lock to the new
// process: it is released just before RestartToApply starts that process, and
// taken back if the restart fails.
func registerInstanceLockHooks(l *instancelock.Lock) {
	lifecycle.OnPreRestart("instance-lock", func(context.Context) { l.Release() })
	lifecycle.OnRestartAborted("instance-lock", func() {
		if err := l.Reacquire(); err != nil {
			log.Printf("[instance] could not take the data folder lock back: %v", err)
		}
	})
}

// acquireInstanceOrExit is called by main() before anything opens the port.
// It returns the held lock, or exits the process: quietly (0) when another
// Bridge already runs (onExisting opens its dashboard), with a message
// otherwise (1).
func acquireInstanceOrExit(port int, onExisting func(port int), onBlocked func(msg string)) *instancelock.Lock {
	dir := config.ConfigDir()
	d, err := claimInstance(dir, port, localVersionURL)
	if err != nil {
		// The folder cannot hold a lock file (read-only, permissions). Do not
		// refuse to run over that; the port is still exclusive.
		log.Printf("[instance] could not take the data folder lock (%v); continuing without it", err)
		return nil
	}
	switch d.Action {
	case instanceOpenExisting:
		onExisting(d.Port)
		os.Exit(0)
	case instanceBlocked:
		onBlocked(instanceBlockedMessage(dir))
		os.Exit(1)
	}
	registerInstanceLockHooks(d.Lock)
	instanceLock = d.Lock
	return d.Lock
}
