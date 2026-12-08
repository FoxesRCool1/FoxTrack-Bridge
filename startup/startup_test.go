package startup

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWindowsCommandQuotesPath(t *testing.T) {
	exe := `C:\Users\Jo Smith\Apps\FoxTrack-Bridge-Windows.exe`
	cmd := windowsCommand(exe)
	if cmd != `"`+exe+`" --background` {
		t.Fatalf("command = %s", cmd)
	}
	got, bg := parseWindowsCommand(cmd)
	if got != exe || !bg {
		t.Fatalf("parse = %q %v", got, bg)
	}
}

func TestParseWindowsCommandOldUnquotedValue(t *testing.T) {
	got, bg := parseWindowsCommand(`C:\Program Files\FoxTrack\bridge.exe`)
	if got != `C:\Program Files\FoxTrack\bridge.exe` || bg {
		t.Fatalf("parse = %q %v", got, bg)
	}
}

func TestDesktopExecRoundTrip(t *testing.T) {
	for _, exe := range []string{
		"/home/pi/.local/bin/foxtrack-bridge",
		"/home/jo smith/My Apps/foxtrack bridge",
		`/opt/we"ird/$HOME/100%/back\slash/bridge`,
	} {
		content := desktopContent(exe)
		got, bg := parseDesktopExec(content)
		if got != exe || !bg {
			t.Errorf("round trip of %q gave %q bg=%v\n%s", exe, got, bg, content)
		}
		if !strings.Contains(content, "Exec=\"") || !strings.Contains(content, "\" --background\n") {
			t.Errorf("Exec line is not quoted with --background:\n%s", content)
		}
	}
}

func TestPlistRoundTripAndBackground(t *testing.T) {
	exe := "/Applications/FoxTrack Bridge & Co.app/Contents/MacOS/foxtrack-bridge"
	args := parsePlistArgs(plistContent(exe))
	if len(args) != 2 || args[0] != exe || args[1] != "--background" {
		t.Fatalf("args = %q", args)
	}
}

func TestTranslocationRefused(t *testing.T) {
	p := "/private/var/folders/ab/xyz/AppTranslocation/1234-5678/d/FoxTrack Bridge.app/Contents/MacOS/foxtrack-bridge"
	if !IsTranslocated(p) {
		t.Fatal("translocated path not detected")
	}
	if err := checkEnablePath(p); err != ErrTranslocated {
		t.Fatalf("err = %v", err)
	}
	if err := checkEnablePath("/Applications/FoxTrack Bridge.app/Contents/MacOS/foxtrack-bridge"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ErrTranslocated.Error(), "Move FoxTrack Bridge to Applications first, then turn on Start at Login.") {
		t.Fatal("message changed")
	}
}

func TestLinuxEnableStaleRefreshDisable(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		t.Skip("uses the XDG autostart entry")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if IsEnabled() || IsStale() {
		t.Fatal("enabled before Enable")
	}
	// Refresh on a disabled entry must not turn it on.
	if did, err := Refresh(); did || err != nil || IsEnabled() {
		t.Fatalf("Refresh enabled a disabled entry: %v %v", did, err)
	}
	// A stale entry from an older version: old path, unquoted, no --background.
	if err := os.MkdirAll(autostartDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	old := "[Desktop Entry]\nType=Application\nName=FoxTrack Bridge\nExec=/old/place/foxtrack-bridge\n"
	if err := os.WriteFile(desktopFilePath(), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsEnabled() || !IsStale() {
		t.Fatal("old entry should be enabled and stale")
	}
	did, err := Refresh()
	if err != nil || !did {
		t.Fatalf("Refresh = %v %v", did, err)
	}
	if IsStale() {
		t.Fatal("still stale after Refresh")
	}
	exe, _ := currentExe()
	if got := storedExe(); got != exe || !storedHasBackground() {
		t.Fatalf("stored %q bg=%v, want %q", got, storedHasBackground(), exe)
	}
	if did, _ := Refresh(); did {
		t.Fatal("Refresh rewrote a current entry")
	}
	if err := Disable(); err != nil || IsEnabled() {
		t.Fatalf("Disable: %v enabled=%v", err, IsEnabled())
	}
	if err := Disable(); err != nil {
		t.Fatalf("second Disable: %v", err)
	}
}

func TestMacEntryWrittenUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	exe := "/Applications/FoxTrack Bridge.app/Contents/MacOS/foxtrack-bridge"
	if err := enableMacOS(exe); err != nil {
		t.Fatal(err)
	}
	if !isEnabledMacOS() || storedExeMacOS() != exe || !storedBackgroundMacOS() {
		t.Fatal("plist did not round trip")
	}
	if !strings.HasPrefix(plistPath(), filepath.Join(home, "Library")) {
		t.Fatal(plistPath())
	}
	if err := disableMacOS(); err != nil || isEnabledMacOS() {
		t.Fatal("not removed")
	}
}

func TestSamePath(t *testing.T) {
	if samePath("", "/x") || !samePath("/a/b/../c", "/a/c") {
		t.Fatal("samePath")
	}
}
