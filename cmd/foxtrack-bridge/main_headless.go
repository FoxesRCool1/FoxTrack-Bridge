//go:build headless

package main

import (
	"log"
	"os"
)

func main() {
	port := mustResolvePort()
	acquireInstanceOrExit(port,
		func(other int) {
			log.Printf("FoxTrack Bridge is already running for this data folder (http://localhost:%d); exiting.", other)
		},
		func(msg string) { log.Print(msg) })
	// After --data-dir is applied, so the log lands in the chosen folder.
	setupLogging()
	log.Println(startLine())
	if err := StartServer(port, nil); err != nil {
		// StartServer logged why. A non-zero exit tells systemd and Docker
		// the Bridge did not run.
		os.Exit(1)
	}
}
