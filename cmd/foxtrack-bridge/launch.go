package main

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"foxtrack-bridge/config"
	"foxtrack-bridge/startup"
)

// launchFlags are the command-line switches that decide how a start behaves.
type launchFlags struct {
	background bool // started by a login entry: no browser
	uninstall  bool // remove login entries, offer to set the data folder aside, exit
	purge      bool // with uninstall: set the data folder aside without asking
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == "--"+name || a == "-"+name {
			return true
		}
	}
	return false
}

func parseLaunchFlags(args []string) launchFlags {
	return launchFlags{
		background: hasFlag(args, "background"),
		uninstall:  hasFlag(args, "uninstall"),
		purge:      hasFlag(args, "purge"),
	}
}

// shouldOpenBrowser: the browser opens only on the very first start of a
// brand-new install, and never for a login start. Later starts by hand do not
// open it; the tray has "Open dashboard".
func shouldOpenBrowser(firstRun, background bool) bool { return firstRun && !background }

// shouldEnableStartup: only a brand-new config turns Start at Login on. An
// existing install keeps whatever it chose.
func shouldEnableStartup(firstRun bool) bool { return firstRun }

// bridgeRunningAt reports whether a FoxTrack Bridge already answers on port.
func bridgeRunningAt(port int) bool {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/api/version", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// renameAside moves dir to <dir>.removed-<date>, adding -2, -3... when that
// name is taken. Nothing is ever deleted. It returns "" when dir is absent.
func renameAside(dir string, now time.Time) (string, error) {
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	base := dir + ".removed-" + now.Format("2006-01-02")
	target := base
	for i := 2; ; i++ {
		if _, err := os.Lstat(target); os.IsNotExist(err) {
			break
		}
		target = fmt.Sprintf("%s-%d", base, i)
	}
	return target, os.Rename(dir, target)
}

// runUninstall removes the login entries and, with --purge or an answer of
// yes, sets the data folder aside. It returns the process exit code. dir is
// the data folder, port the dashboard port (a running Bridge would put files
// back), interactive whether in can be asked.
func runUninstall(fl launchFlags, dir string, port int, running func(int) bool, in io.Reader, interactive bool, out io.Writer, now time.Time) int {
	code := 0
	if err := startup.RemoveAll(); err != nil {
		fmt.Fprintf(out, "Could not remove the start-at-login entry: %v\n", err)
		code = 1
	} else {
		fmt.Fprintln(out, "Removed the start-at-login entry.")
	}

	if running != nil && running(port) {
		fmt.Fprintln(out, "FoxTrack Bridge is still running. Quit it from the tray (or stop the service), then run this again to set the data folder aside.")
		return code
	}

	doMove := fl.purge
	if !doMove && interactive {
		fmt.Fprintf(out, "Set the data folder aside too?\n  %s\nIt is renamed, not deleted. [y/N] ", dir)
		ans, _ := bufio.NewReader(in).ReadString('\n')
		doMove = strings.HasPrefix(strings.ToLower(strings.TrimSpace(ans)), "y")
	}
	if !doMove {
		fmt.Fprintf(out, "Your settings and printers were left at:\n  %s\nRun with --uninstall --purge to set that folder aside.\n", dir)
		return code
	}
	moved, err := renameAside(dir, now)
	switch {
	case err != nil:
		fmt.Fprintf(out, "Could not set the data folder aside: %v\n", err)
		code = 1
	case moved == "":
		fmt.Fprintln(out, "There is no data folder to set aside.")
	default:
		fmt.Fprintf(out, "Data folder renamed to:\n  %s\nDelete it yourself when you are sure you do not need it.\n", moved)
	}
	return code
}

// stdinIsTerminal reports whether stdin is an interactive terminal.
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// handleUninstallFlag runs --uninstall and exits. Called before anything
// starts, so it never opens the port or touches the config.
func handleUninstallFlag() {
	fl := parseLaunchFlags(os.Args[1:])
	if !fl.uninstall {
		return
	}
	port := defaultPort
	if p, err := defaultPortFromEnv(); err == nil {
		port = p
	}
	if p, _, err := resolvePort(os.Args[1:], port); err == nil {
		port = p
	}
	os.Exit(runUninstall(fl, config.ConfigDir(), port, bridgeRunningAt, os.Stdin, stdinIsTerminal(), os.Stdout, time.Now()))
}

// applyLoginPolicy is what a start does about Start at Login. A brand-new
// install turns it on once; any other start leaves the user's choice alone and
// only repairs an enabled entry that points somewhere else (the app moved).
func applyLoginPolicy(firstRun bool, enable func() error, refresh func() (bool, error)) error {
	if shouldEnableStartup(firstRun) {
		return enable()
	}
	_, err := refresh()
	return err
}
