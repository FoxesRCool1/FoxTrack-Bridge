package main

import (
	"fmt"
	"os"
	"path/filepath"

	"foxtrack-bridge/config"
)

// resetResultFile is where --reset-password leaves its answer. The Windows
// build has no console, so a message printed there is never seen.
const resetResultFile = "reset-password-result.txt"

// reportResetResult prints the --reset-password result, saves it beside the
// config, and on Windows shows it in a message box.
func reportResetResult(msg string) {
	fmt.Println(msg)
	path := filepath.Join(config.ConfigDir(), resetResultFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		_ = os.WriteFile(path, []byte(msg+"\n"), 0o600)
	}
	showMessage("FoxTrack Bridge", msg)
}
