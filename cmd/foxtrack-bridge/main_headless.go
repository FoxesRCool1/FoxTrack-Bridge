//go:build headless

package main

import (
	"log"
	"os"
)

func main() {
	setupLogging()
	port := mustResolvePort()
	log.Println(startLine())
	if err := StartServer(port, nil); err != nil {
		// StartServer logged why. A non-zero exit tells systemd and Docker
		// the Bridge did not run.
		os.Exit(1)
	}
}
