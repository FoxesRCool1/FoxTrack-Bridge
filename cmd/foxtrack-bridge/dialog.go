//go:build !headless && !windows

package main

import (
	"os/exec"
	"runtime"
	"strings"
)

// showMessage tells a user who started the Bridge from a desktop icon (no
// terminal) why it did not start. Best effort: stderr already has the text.
func showMessage(title, msg string) {
	switch runtime.GOOS {
	case "darwin":
		script := `display dialog ` + appleQuote(msg) + ` with title ` + appleQuote(title) + ` buttons {"OK"} with icon stop`
		_ = exec.Command("osascript", "-e", script).Run()
	default:
		if p, err := exec.LookPath("zenity"); err == nil {
			_ = exec.Command(p, "--error", "--title", title, "--text", msg).Run()
		} else if p, err := exec.LookPath("notify-send"); err == nil {
			_ = exec.Command(p, title, msg).Run()
		}
	}
}

func appleQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
