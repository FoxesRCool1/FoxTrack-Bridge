// Package safego runs background work that must never take the Bridge down.
// A panic in a listener (Spoolman, notifications, maintenance) is logged and
// swallowed instead of crashing the process mid-print.
package safego

import (
	"log"
	"runtime/debug"
)

// Go runs fn on its own goroutine and recovers any panic, logging it under name.
func Go(name string, fn func()) {
	go Run(name, fn)
}

// Run calls fn on the current goroutine and recovers any panic, logging it
// under name. It reports whether fn returned without panicking.
func Run(name string, fn func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[safego] %s panicked: %v\n%s", name, r, debug.Stack())
			ok = false
		}
	}()
	fn()
	return true
}
