// Package lifecycle holds the hooks that must run before the Bridge exits on
// purpose to restart (an update). Each feature registers its own hook, so the
// outbox flush, the instance lock release and any later check stay separate.
package lifecycle

import (
	"context"
	"log"
	"sync"
	"time"

	"foxtrack-bridge/internal/safego"
)

type hook struct {
	name string
	fn   func(ctx context.Context)
}

var (
	mu    sync.Mutex
	hooks []hook
)

// OnPreRestart registers fn to run before a planned restart. Hooks run in
// registration order and share one deadline; fn should return promptly when
// ctx is done. A panicking hook is logged and the rest still run.
func OnPreRestart(name string, fn func(ctx context.Context)) {
	mu.Lock()
	hooks = append(hooks, hook{name, fn})
	mu.Unlock()
}

// RunPreRestart runs every registered hook, in order, within timeout overall.
func RunPreRestart(timeout time.Duration) {
	mu.Lock()
	hs := append([]hook(nil), hooks...)
	mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for _, h := range hs {
		if ctx.Err() != nil {
			log.Printf("[lifecycle] out of time before %q ran", h.name)
			return
		}
		safego.Run("pre-restart "+h.name, func() { h.fn(ctx) })
	}
}

// Reset drops every hook. For tests.
func Reset() {
	mu.Lock()
	hooks = nil
	mu.Unlock()
	abortMu.Lock()
	abortHooks = nil
	abortMu.Unlock()
}

var (
	abortMu    sync.Mutex
	abortHooks []hook
)

// OnRestartAborted registers fn to run when a planned restart failed after
// the pre-restart hooks ran (the new binary could not be started), so a hook
// that released something (the instance lock) can take it back.
func OnRestartAborted(name string, fn func()) {
	abortMu.Lock()
	abortHooks = append(abortHooks, hook{name, func(context.Context) { fn() }})
	abortMu.Unlock()
}

// RunRestartAborted runs every OnRestartAborted hook in order.
func RunRestartAborted() {
	abortMu.Lock()
	hs := append([]hook(nil), abortHooks...)
	abortMu.Unlock()
	for _, h := range hs {
		safego.Run("restart-aborted "+h.name, func() { h.fn(context.Background()) })
	}
}
