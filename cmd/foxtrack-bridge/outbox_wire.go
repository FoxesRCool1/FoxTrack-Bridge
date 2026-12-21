package main

import (
	"strings"

	"foxtrack-bridge/webhook"
)

// startOutbox connects the history outbox to the saved FoxTrack token (read
// fresh on every replay, so a replaced token is picked up) and replays what
// an earlier run left on disk.
func startOutbox() {
	webhook.SetTokenSource(func() string {
		configMutex.RLock()
		defer configMutex.RUnlock()
		if configStore == nil {
			return ""
		}
		return strings.TrimSpace(configStore.FoxTrack2APIKey)
	})
	webhook.StartOutbox()
}
