//go:build !windows && headless

package main

// showMessage has nowhere to show a box in a headless build; the caller has
// already written the message to stderr. The tray build uses dialog.go.
func showMessage(string, string) {}
