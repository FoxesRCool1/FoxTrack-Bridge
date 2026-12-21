// Package startup handles registering FoxTrack Bridge to run at system login.
//
// Every login entry this version writes runs the Bridge with --background, so
// a login start never opens a browser window.
package startup

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// BackgroundFlag is passed by every login entry: start hidden, no browser.
const BackgroundFlag = "--background"

var (
	instanceMu   sync.Mutex
	instanceKey  string   // "" for the default data folder
	instanceArgs []string // written into the login entry after --background
)

// SetInstance names this Bridge's login entry and the extra arguments it
// starts with. A Bridge on its own data folder (--data-dir) gets an entry of
// its own, keyed by that folder, so two Bridges never overwrite each other's
// entry; args (--data-dir, --port) are written into it so the Bridge comes
// back on the same folder and port after a reboot. dataDir is "" for the
// default folder. Call it before Enable, Refresh or IsStale.
func SetInstance(dataDir string, args []string) {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	instanceKey = ""
	if dataDir != "" {
		sum := sha256.Sum256([]byte(dataDir))
		instanceKey = "-" + hex.EncodeToString(sum[:4])
	}
	instanceArgs = append([]string(nil), args...)
}

func instance() (key string, args []string) {
	instanceMu.Lock()
	defer instanceMu.Unlock()
	return instanceKey, append([]string(nil), instanceArgs...)
}

// ErrTranslocated is returned when macOS runs the app from a randomised,
// read-only App Translocation path. A login entry pointing there would break
// at the next reboot.
var ErrTranslocated = errors.New("Move FoxTrack Bridge to Applications first, then turn on Start at Login.")

// IsTranslocated reports whether exe sits under a macOS App Translocation path.
func IsTranslocated(exe string) bool {
	return strings.Contains(filepath.ToSlash(exe), "/AppTranslocation/")
}

// checkEnablePath refuses a path a login entry cannot rely on.
func checkEnablePath(exe string) error {
	if IsTranslocated(exe) {
		return ErrTranslocated
	}
	return nil
}

func currentExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Abs(exe)
}

// Enable writes the login entry for this executable.
func Enable() error {
	exe, err := currentExe()
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		if err := checkEnablePath(exe); err != nil {
			return err
		}
	}
	switch runtime.GOOS {
	case "windows":
		return enableWindows(exe)
	case "darwin":
		return enableMacOS(exe)
	default:
		return enableLinux(exe)
	}
}

// Disable removes the login entry. A missing entry is not an error.
func Disable() error {
	switch runtime.GOOS {
	case "windows":
		return disableWindows()
	case "darwin":
		return disableMacOS()
	default:
		return disableLinux()
	}
}

// IsEnabled reports whether a login entry exists, whatever it points at.
func IsEnabled() bool {
	switch runtime.GOOS {
	case "windows":
		return isEnabledWindows()
	case "darwin":
		return isEnabledMacOS()
	default:
		return isEnabledLinux()
	}
}

// storedExe returns the executable path a login entry runs ("" if none).
func storedExe() string {
	switch runtime.GOOS {
	case "windows":
		return storedExeWindows()
	case "darwin":
		return storedExeMacOS()
	default:
		return storedExeLinux()
	}
}

// IsStale reports an enabled entry that does not run this executable, that
// lacks --background, or whose arguments differ from this Bridge's
// (--data-dir, --port): the app was moved, updated into a new place, the
// entry was written by an older version, or the folder or port changed.
func IsStale() bool {
	if !IsEnabled() {
		return false
	}
	exe, err := currentExe()
	if err != nil {
		return false
	}
	return !samePath(storedExe(), exe) || !storedHasBackground() || !storedMatchesArgs()
}

// storedMatchesArgs reports whether the stored entry is exactly what this
// Bridge would write for the program it runs, arguments included.
func storedMatchesArgs() bool {
	exe := storedExe()
	switch runtime.GOOS {
	case "windows":
		v, ok := storedValueWindows()
		return ok && v == windowsCommand(exe)
	case "darwin":
		b, err := os.ReadFile(plistPath())
		return err == nil && string(b) == plistContent(exe)
	default:
		b, err := os.ReadFile(desktopFilePath())
		return err == nil && string(b) == desktopContent(exe)
	}
}

func storedHasBackground() bool {
	switch runtime.GOOS {
	case "windows":
		return storedBackgroundWindows()
	case "darwin":
		return storedBackgroundMacOS()
	default:
		return storedBackgroundLinux()
	}
}

// Refresh rewrites an enabled but stale entry so it points at this
// executable. It never turns startup on, and does nothing when the entry is
// current or off: the user's choice is kept. It reports whether it rewrote.
func Refresh() (bool, error) {
	if !IsStale() {
		return false, nil
	}
	if err := Enable(); err != nil {
		return false, err
	}
	return true, nil
}

// RemoveAll removes every login entry this app can have written on this OS:
// the default one and those of Bridges on their own data folders.
func RemoveAll() error {
	if err := Disable(); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "windows":
		return removeAllWindows()
	case "darwin":
		return removeGlob(filepath.Join(launchAgentsDir(), "com.foxtrack.bridge*.plist"))
	default:
		return removeGlob(filepath.Join(autostartDir(), "foxtrack-bridge*.desktop"))
	}
}

func removeGlob(pattern string) error {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, m := range matches {
		if err := os.Remove(m); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// ── Command quoting ──────────────────────────────────────────────────────────

// windowsCommand is the Run value: the quoted path, then --background, then
// this Bridge's own arguments (SetInstance), each quoted.
func windowsCommand(exe string) string {
	out := `"` + exe + `" ` + BackgroundFlag
	_, args := instance()
	for _, a := range args {
		out += " " + windowsArg(a)
	}
	return out
}

// windowsArg quotes one argument for a Windows command line, the way
// CommandLineToArgvW reads it back: double quotes, a quote escaped with a
// backslash, and backslashes doubled only where they precede a quote.
func windowsArg(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\\':
			slashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, slashes+1))
			slashes = 0
		default:
			slashes = 0
		}
		b.WriteByte(c)
	}
	b.WriteString(strings.Repeat(`\`, slashes))
	b.WriteByte('"')
	return b.String()
}

// parseWindowsCommand splits a Run value into the executable and whether it
// carries --background. It accepts the old unquoted form too.
func parseWindowsCommand(v string) (exe string, background bool) {
	v = strings.TrimSpace(v)
	rest := ""
	if strings.HasPrefix(v, `"`) {
		end := strings.Index(v[1:], `"`)
		if end < 0 {
			return strings.Trim(v, `"`), false
		}
		exe, rest = v[1:1+end], v[2+end:]
	} else if i := strings.Index(strings.ToLower(v), ".exe"); i >= 0 {
		// An unquoted path may hold spaces; the program ends at ".exe".
		exe, rest = v[:i+4], v[i+4:]
	} else {
		exe = v
	}
	return exe, hasArg(strings.Fields(rest))
}

func hasArg(args []string) bool {
	for _, a := range args {
		if a == BackgroundFlag {
			return true
		}
	}
	return false
}

// ── Linux (XDG autostart) ────────────────────────────────────────────────────

func autostartDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "autostart")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "autostart")
}

func desktopFilePath() string {
	key, _ := instance()
	return filepath.Join(autostartDir(), "foxtrack-bridge"+key+".desktop")
}

// desktopExecQuote quotes one argument for a .desktop Exec= line, per the
// Desktop Entry spec: double quotes, with " ` $ \ escaped by a backslash,
// and % doubled so it is not read as a field code. Inside the key value each
// escaping backslash is itself doubled, so a literal backslash is written as four.
func desktopExecQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '`', '$':
			b.WriteString(`\\`)
			b.WriteRune(r)
		case '\\':
			b.WriteString(`\\\\`)
		case '%':
			b.WriteString("%%")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func desktopContent(exe string) string {
	extra := ""
	_, args := instance()
	for _, a := range args {
		extra += " " + desktopExecQuote(a)
	}
	return fmt.Sprintf("[Desktop Entry]\nType=Application\nName=FoxTrack Bridge\nExec=%s %s%s\nHidden=false\nNoDisplay=false\nX-GNOME-Autostart-enabled=true\n",
		desktopExecQuote(exe), BackgroundFlag, extra)
}

// parseDesktopExec reads the program and --background out of the Exec= line
// of a .desktop file, undoing desktopExecQuote.
func parseDesktopExec(content string) (exe string, background bool) {
	for _, line := range strings.Split(content, "\n") {
		v, ok := strings.CutPrefix(line, "Exec=")
		if !ok {
			continue
		}
		args := splitDesktopExec(v)
		if len(args) == 0 {
			return "", false
		}
		return args[0], hasArg(args[1:])
	}
	return "", false
}

func splitDesktopExec(v string) []string {
	var args []string
	var cur strings.Builder
	inQuote, have := false, false
	rs := []rune(strings.TrimSpace(v))
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case inQuote && r == '\\' && i+3 < len(rs) && rs[i+1] == '\\' && rs[i+2] == '\\' && rs[i+3] == '\\':
			cur.WriteRune('\\') // four backslashes are one
			i += 3
		case inQuote && r == '\\' && i+2 < len(rs) && rs[i+1] == '\\':
			// two backslashes escape the next character
			cur.WriteRune(rs[i+2])
			i += 2
		case inQuote && r == '"':
			inQuote = false
		case !inQuote && r == '"':
			inQuote, have = true, true
		case !inQuote && (r == ' ' || r == '\t'):
			if have || cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
				have = false
			}
		case r == '%' && i+1 < len(rs) && rs[i+1] == '%':
			cur.WriteRune('%')
			i++
		default:
			cur.WriteRune(r)
		}
	}
	if have || cur.Len() > 0 {
		args = append(args, cur.String())
	}
	return args
}

func enableLinux(exe string) error {
	if err := os.MkdirAll(autostartDir(), 0755); err != nil {
		return err
	}
	return os.WriteFile(desktopFilePath(), []byte(desktopContent(exe)), 0644)
}

func disableLinux() error {
	err := os.Remove(desktopFilePath())
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func isEnabledLinux() bool {
	_, err := os.Stat(desktopFilePath())
	return err == nil
}

func storedExeLinux() string {
	b, err := os.ReadFile(desktopFilePath())
	if err != nil {
		return ""
	}
	exe, _ := parseDesktopExec(string(b))
	return exe
}

func storedBackgroundLinux() bool {
	b, err := os.ReadFile(desktopFilePath())
	if err != nil {
		return false
	}
	_, bg := parseDesktopExec(string(b))
	return bg
}

// ── macOS (LaunchAgent) ──────────────────────────────────────────────────────

func launchAgentsDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents")
}

// plistLabel is the LaunchAgent label: one per data folder (SetInstance).
func plistLabel() string {
	key, _ := instance()
	return "com.foxtrack.bridge" + key
}

func plistPath() string {
	return filepath.Join(launchAgentsDir(), plistLabel()+".plist")
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func plistContent(exe string) string {
	extra := ""
	_, args := instance()
	for _, a := range args {
		extra += "<string>" + xmlEscape(a) + "</string>"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>%s</string>%s</array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><false/>
</dict></plist>`, xmlEscape(plistLabel()), xmlEscape(exe), BackgroundFlag, extra)
}

// parsePlistArgs returns the ProgramArguments strings of a plist this package
// wrote.
func parsePlistArgs(content string) []string {
	_, after, ok := strings.Cut(content, "<key>ProgramArguments</key>")
	if !ok {
		return nil
	}
	arr, _, ok := strings.Cut(after, "</array>")
	if !ok {
		return nil
	}
	var out []string
	for _, part := range strings.Split(arr, "<string>")[1:] {
		s, _, ok := strings.Cut(part, "</string>")
		if !ok {
			continue
		}
		out = append(out, strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(s))
	}
	return out
}

func enableMacOS(exe string) error {
	if err := os.MkdirAll(filepath.Dir(plistPath()), 0755); err != nil {
		return err
	}
	return os.WriteFile(plistPath(), []byte(plistContent(exe)), 0644)
}

func disableMacOS() error {
	err := os.Remove(plistPath())
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func isEnabledMacOS() bool {
	_, err := os.Stat(plistPath())
	return err == nil
}

func storedExeMacOS() string {
	b, err := os.ReadFile(plistPath())
	if err != nil {
		return ""
	}
	if args := parsePlistArgs(string(b)); len(args) > 0 {
		return args[0]
	}
	return ""
}

func storedBackgroundMacOS() bool {
	b, err := os.ReadFile(plistPath())
	if err != nil {
		return false
	}
	return hasArg(parsePlistArgs(string(b)))
}
