//go:build headless

package main

import (
	"testing"

	"foxtrack-bridge/config"
)

// A save from a dashboard that does not know update_channel must not reset it.
func TestResolveConfigUpdate_KeepsUpdateChannelWhenOmitted(t *testing.T) {
	old := &config.Config{APIKey: "k", UpdateChannel: "beta", Printers: []config.Printer{{Name: "P1"}}}
	got, err := resolveConfigUpdate(old, []byte(`{"auto_update":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.UpdateChannel != "beta" {
		t.Fatalf("update_channel = %q, want beta kept", got.UpdateChannel)
	}
	got, err = resolveConfigUpdate(old, []byte(`{"update_channel":"stable"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.UpdateChannel != "stable" {
		t.Fatalf("explicit update_channel not applied: %q", got.UpdateChannel)
	}
}
