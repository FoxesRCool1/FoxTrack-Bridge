package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	"foxtrack-bridge/config"
)

const defaultPort = 8080

// defaultPortFromEnv resolves the port to use when --port is not passed:
// FOXTRACK_BRIDGE_PORT if set and valid (1 to 65535), otherwise defaultPort.
func defaultPortFromEnv() (int, error) {
	v := os.Getenv("FOXTRACK_BRIDGE_PORT")
	if v == "" {
		return defaultPort, nil
	}
	p, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("FOXTRACK_BRIDGE_PORT is set to %q, which isn't a port number. Use 1 to 65535, or remove it to use %d.", v, defaultPort)
	}
	return p, nil
}

// resolvePort parses --port and --data-dir out of args against the given
// default port. It is the single source of truth for the bridge's listen
// port: every self-referential URL (startup banner, systray "Open
// Dashboard") must read the value it returns rather than assuming a port.
// dataDir is "" when --data-dir was not passed.
func resolvePort(args []string, defaultPort int) (port int, dataDir string, err error) {
	fs := flag.NewFlagSet("foxtrack-bridge", flag.ContinueOnError)
	p := fs.Int("port", defaultPort, "port for the dashboard and API to listen on (env FOXTRACK_BRIDGE_PORT)")
	dir := fs.String("data-dir", "", "folder for the config, history and backups (env "+config.DataDirEnv+")")
	// Parsed by handleResetPasswordFlag; declared so the flag set accepts it.
	fs.Bool("reset-password", false, "remove the dashboard password and exit")
	// Read by parseLaunchFlags; declared here so the parser accepts them.
	fs.Bool("background", false, "started at login: do not open the browser")
	fs.Bool("uninstall", false, "remove the start-at-login entry and offer to set the data folder aside, then exit")
	fs.Bool("purge", false, "with --uninstall: set the data folder aside without asking")
	if err := fs.Parse(args); err != nil {
		// flag package already printed the error and usage to fs.Output().
		return 0, "", err
	}
	return *p, *dir, nil
}

// handleResetPasswordFlag removes the dashboard password and exits when the
// Bridge was started with --reset-password. The tray build calls it before
// the tray appears.
func handleResetPasswordFlag() {
	for _, a := range os.Args[1:] {
		if a == "--reset-password" || a == "-reset-password" {
			if err := resetPasswordFromCLI(); err != nil {
				fmt.Fprintln(os.Stderr, "Could not remove the password:", err)
				os.Exit(1)
			}
			os.Exit(0)
		}
	}
}

// mustResolvePort is the process-level entry point: exits 0 on -h/--help
// (usage already printed by fs.Parse), exits 1 on any flag parse error
// (ditto), and exits 1 with its own message on a bad FOXTRACK_BRIDGE_PORT.
// --data-dir is applied here, before anything reads the data folder
// (including --reset-password).
func mustResolvePort() int {
	envDefault, envErr := defaultPortFromEnv()
	if envErr != nil {
		envDefault = defaultPort
	}
	port, dataDir, err := resolvePort(os.Args[1:], envDefault)
	if err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		os.Exit(1)
	}
	if dataDir != "" {
		config.SetDataDir(dataDir)
		// Children inherit it (a Linux relaunch, a helper the update starts),
		// so the folder survives even where arguments are not passed on.
		os.Setenv(config.DataDirEnv, config.ConfigDir())
	}
	// Both act on the chosen data folder, so they run after --data-dir.
	handleResetPasswordFlag()
	handleUninstallFlag()
	if envErr != nil && !portFlagGiven(os.Args[1:]) {
		fmt.Fprintln(os.Stderr, envErr)
		os.Exit(1)
	}
	return port
}

// portFlagGiven reports whether args carry --port, which overrides a bad env.
func portFlagGiven(args []string) bool {
	for _, a := range args {
		if a == "--port" || a == "-port" || strings.HasPrefix(a, "--port=") || strings.HasPrefix(a, "-port=") {
			return true
		}
	}
	return false
}

// loginArgs are the flags written into the Start at Login entry, so a Bridge
// on its own data folder or port comes back on them after a reboot (the
// environment variables are not set at login). dataDir is "" for the default
// folder. The folder is written as the absolute path in use, whether it came
// from --data-dir or FOXTRACK_BRIDGE_DATA_DIR.
func loginArgs(port int) (dataDir string, args []string) {
	if config.DataDirOverridden() {
		dataDir = config.ConfigDir()
		args = append(args, "--data-dir", dataDir)
	}
	if port != defaultPort {
		args = append(args, "--port", strconv.Itoa(port))
	}
	return dataDir, args
}
