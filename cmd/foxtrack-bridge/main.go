//go:build !headless

package main

import (
	"fmt"
	"log"
	"os/exec"
	"runtime"

	"github.com/getlantern/systray"

	"foxtrack-bridge/startup"
)

func main() {
	handleResetPasswordFlag()
	setupLogging()
	log.Println(startLine())
	systray.Run(onReady, onExit)
}

func onReady() {
	systray.SetIcon(iconBytes)
	systray.SetTitle("FoxTrack Bridge")
	systray.SetTooltip("FoxTrack Bridge: 3D Printer Integration")

	mOpen := systray.AddMenuItem("Open Dashboard", "Open FoxTrack Bridge in browser")
	systray.AddSeparator()

	startupLabel := startupMenuLabel()
	mStartup := systray.AddMenuItem(startupLabel, "Start FoxTrack Bridge automatically at login")
	systray.AddSeparator()

	mQuit := systray.AddMenuItem("Quit FoxTrack Bridge", "Stop the bridge and exit")

	port := mustResolvePort()
	dashboardURL := fmt.Sprintf("http://localhost:%d", port)

	// Start HTTP server + MQTT connections in background. StartServer opens
	// the port first; when it cannot, nothing else starts and it returns why.
	listening := make(chan struct{})
	failed := make(chan error, 1)
	go func() {
		err := StartServer(port, func() { close(listening) })
		select {
		case <-listening: // it served; StartServer logged why it stopped
		default:
			failed <- err
		}
	}()

	// Open the browser once the dashboard answers. A Bridge that could not
	// open its port says why in the tray instead; Quit still works.
	go func() {
		select {
		case <-listening:
			openBrowser(dashboardURL)
		case err := <-failed:
			systray.SetTitle("FoxTrack Bridge: not running")
			systray.SetTooltip(err.Error())
			mOpen.SetTitle(err.Error())
			mOpen.Disable()
		}
	}()

	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				openBrowser(dashboardURL)

			case <-mStartup.ClickedCh:
				if startup.IsEnabled() {
					_ = startup.Disable()
					mStartup.SetTitle("Enable: Start at Login")
				} else {
					if err := startup.Enable(); err != nil {
						fmt.Printf("Could not enable startup: %v\n", err)
					} else {
						mStartup.SetTitle("Disable: Start at Login")
					}
				}

			case <-mQuit.ClickedCh:
				systray.Quit()
			}
		}
	}()
}

func onExit() { rtspShutdown() }

func startupMenuLabel() string {
	if startup.IsEnabled() {
		return "Disable: Start at Login"
	}
	return "Enable: Start at Login"
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}
