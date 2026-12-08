//go:build !headless

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"time"

	"github.com/getlantern/systray"

	"foxtrack-bridge/config"
	"foxtrack-bridge/startup"
)

const trayTooltip = "FoxTrack Bridge: 3D Printer Integration"

// listenPort is the port this Bridge serves on, read once in main.
var listenPort int

func main() {
	// Flags first: --data-dir must apply before --reset-password, --uninstall,
	// the lock and the log file touch the data folder.
	listenPort = mustResolvePort()
	// Start at Login: an entry of its own per data folder, with the flags.
	startup.SetInstance(loginArgs(listenPort))
	// Before any tray icon or log file: a second Bridge on the same data
	// folder opens the first one's dashboard (not at a login start) and
	// exits quietly.
	background := parseLaunchFlags(os.Args[1:]).background
	acquireInstanceOrExit(listenPort,
		func(port int) {
			if !background {
				openBrowser(fmt.Sprintf("http://localhost:%d", port))
			}
		},
		func(msg string) {
			fmt.Fprintln(os.Stderr, msg)
			showMessage("FoxTrack Bridge", msg)
		})
	// After --data-dir is applied, so the log lands in the chosen folder.
	setupLogging()
	log.Println(startLine())
	systray.Run(onReady, onExit)
}

// trayTooltipText is the tooltip with any current notice added, so a problem
// shows where the user can see it without a console.
func trayTooltipText() string {
	text := trayTooltip
	for _, n := range currentNotices() {
		text += "\n" + n.Text
	}
	return text
}

func onReady() {
	systray.SetIcon(iconBytes)
	systray.SetTitle("FoxTrack Bridge")
	systray.SetTooltip(trayTooltip)

	mOpen := systray.AddMenuItem("Open Dashboard", "Open FoxTrack Bridge in browser")
	systray.AddSeparator()

	startupLabel := startupMenuLabel()
	mStartup := systray.AddMenuItem(startupLabel, "Start FoxTrack Bridge automatically at login")
	systray.AddSeparator()

	mRemove := systray.AddMenuItem("Remove start-at-login and quit", "Turn off Start at Login, then stop the bridge and exit")
	mQuit := systray.AddMenuItem("Quit FoxTrack Bridge", "Stop the bridge and exit")

	flags := parseLaunchFlags(os.Args[1:])
	// Decided before the server starts: it may create files that hide a first run.
	firstRun := config.IsFirstRun()
	if err := applyLoginPolicy(firstRun, startup.Enable, startup.Refresh); err != nil {
		setNotice(noticeStartup, "Could not set up Start at Login: "+err.Error())
	}
	mStartup.SetTitle(startupMenuLabel())
	systray.SetTooltip(trayTooltipText())

	port := listenPort
	onStartupError = func(reason string) {
		systray.SetTitle("FoxTrack Bridge: not running")
		// A notice, so the tooltip refresh below keeps showing it.
		setNotice(noticeStartupError, reason)
		systray.SetTooltip(trayTooltipText())
	}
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

	// Open the browser once the dashboard answers, but only on the first start
	// of a new install and never for a login start. A Bridge that could not
	// open its port says why in the tray instead; Quit still works. A second
	// copy started while one runs opens the running dashboard and leaves.
	go func() {
		select {
		case <-listening:
			if firstRun {
				_ = config.MarkFirstRunDone()
			}
			if shouldOpenBrowser(firstRun, flags.background) {
				openBrowser(dashboardURL)
			}
		case err := <-failed:
			var pe portError
			if errors.As(err, &pe) && bridgeRunningAt(port) {
				if !flags.background {
					openBrowser(dashboardURL)
				}
				systray.Quit()
				return
			}
			systray.SetTitle("FoxTrack Bridge: not running")
			systray.SetTooltip(err.Error())
			mOpen.SetTitle(err.Error())
			mOpen.Disable()
		}
	}()

	// The tooltip follows the notices (a login-entry error, Local Network).
	go func() {
		for range time.Tick(15 * time.Second) {
			systray.SetTooltip(trayTooltipText())
		}
	}()

	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				openBrowser(dashboardURL)

			case <-mStartup.ClickedCh:
				var err error
				if startup.IsEnabled() {
					if err = startup.Disable(); err != nil {
						setNotice(noticeStartup, "Could not turn off Start at Login: "+err.Error())
					}
				} else if err = startup.Enable(); err != nil {
					setNotice(noticeStartup, "Could not turn on Start at Login: "+err.Error())
				}
				if err == nil {
					clearNotice(noticeStartup)
				}
				mStartup.SetTitle(startupMenuLabel())
				systray.SetTooltip(trayTooltipText())

			case <-mRemove.ClickedCh:
				if err := startup.RemoveAll(); err != nil {
					setNotice(noticeStartup, "Could not remove Start at Login: "+err.Error())
					systray.SetTooltip(trayTooltipText())
					continue
				}
				systray.Quit()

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
