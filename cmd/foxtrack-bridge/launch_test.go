//go:build headless

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseLaunchFlags(t *testing.T) {
	fl := parseLaunchFlags([]string{"--port", "9000", "--background"})
	if !fl.background || fl.uninstall || fl.purge {
		t.Fatalf("%+v", fl)
	}
	fl = parseLaunchFlags([]string{"--uninstall", "--purge"})
	if !fl.uninstall || !fl.purge || fl.background {
		t.Fatalf("%+v", fl)
	}
}

func TestResolvePortAcceptsLaunchFlags(t *testing.T) {
	p, _, err := resolvePort([]string{"--background", "--port", "9123"}, 8080)
	if err != nil || p != 9123 {
		t.Fatalf("%d %v", p, err)
	}
	if _, _, err := resolvePort([]string{"--uninstall", "--purge"}, 8080); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserOnlyOnFirstForegroundStart(t *testing.T) {
	cases := []struct{ first, bg, want bool }{
		{true, false, true},   // brand-new install, started by hand
		{true, true, false},   // never for a login start
		{false, false, false}, // later start by hand: tray has Open dashboard
		{false, true, false},  // the login entry
	}
	for _, c := range cases {
		if got := shouldOpenBrowser(c.first, c.bg); got != c.want {
			t.Errorf("first=%v bg=%v: %v", c.first, c.bg, got)
		}
	}
}

func TestLoginPolicyFirstRunEnablesOnceExistingKeepsChoice(t *testing.T) {
	enabled, refreshed := 0, 0
	enable := func() error { enabled++; return nil }
	refresh := func() (bool, error) { refreshed++; return false, nil }

	if err := applyLoginPolicy(true, enable, refresh); err != nil || enabled != 1 || refreshed != 0 {
		t.Fatalf("first run: enabled=%d refreshed=%d err=%v", enabled, refreshed, err)
	}
	if err := applyLoginPolicy(false, enable, refresh); err != nil || enabled != 1 || refreshed != 1 {
		t.Fatalf("later start must not enable: enabled=%d refreshed=%d err=%v", enabled, refreshed, err)
	}
	boom := errors.New("denied")
	if err := applyLoginPolicy(true, func() error { return boom }, refresh); err != boom {
		t.Fatalf("enable error lost: %v", err)
	}
}

func TestRenameAsideNeverDeletes(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "FoxTrack-Bridge")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"printers":[1]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	got, err := renameAside(dir, day)
	if err != nil || got != dir+".removed-2026-12-08" {
		t.Fatalf("%q %v", got, err)
	}
	b, err := os.ReadFile(filepath.Join(got, "config.json"))
	if err != nil || !strings.Contains(string(b), "printers") {
		t.Fatalf("data not kept: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("original folder still there")
	}
	// A second uninstall the same day must not overwrite the first.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	got2, err := renameAside(dir, day)
	if err != nil || got2 != dir+".removed-2026-12-08-2" {
		t.Fatalf("%q %v", got2, err)
	}
	if _, err := os.Stat(got); err != nil {
		t.Fatal("first backup lost")
	}
	if p, err := renameAside(filepath.Join(root, "nothing"), day); p != "" || err != nil {
		t.Fatalf("missing dir: %q %v", p, err)
	}
}

func TestRunUninstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	mk := func() string {
		d := filepath.Join(t.TempDir(), "FoxTrack-Bridge")
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "config.json"), []byte("{}"), 0o600)
		return d
	}
	notRunning := func(int) bool { return false }

	// Headless without --purge: entries removed, data kept.
	d := mk()
	var out bytes.Buffer
	if code := runUninstall(launchFlags{uninstall: true}, d, 8080, notRunning, strings.NewReader(""), false, &out, now); code != 0 {
		t.Fatalf("code %d: %s", code, out.String())
	}
	if _, err := os.Stat(d); err != nil || !strings.Contains(out.String(), "--uninstall --purge") {
		t.Fatalf("data folder should stay: %s", out.String())
	}

	// --purge renames aside.
	out.Reset()
	if code := runUninstall(launchFlags{uninstall: true, purge: true}, d, 8080, notRunning, strings.NewReader(""), false, &out, now); code != 0 {
		t.Fatalf("code %d: %s", code, out.String())
	}
	if _, err := os.Stat(d + ".removed-2026-12-08/config.json"); err != nil {
		t.Fatalf("not renamed: %v\n%s", err, out.String())
	}

	// Prompt: yes moves, no keeps.
	d = mk()
	out.Reset()
	runUninstall(launchFlags{uninstall: true}, d, 8080, notRunning, strings.NewReader("n\n"), true, &out, now)
	if _, err := os.Stat(d); err != nil {
		t.Fatal("answered no but moved")
	}
	runUninstall(launchFlags{uninstall: true}, d, 8080, notRunning, strings.NewReader("y\n"), true, &out, now)
	if _, err := os.Stat(d); !os.IsNotExist(err) {
		t.Fatal("answered yes but kept")
	}

	// A running Bridge: nothing moved.
	d = mk()
	out.Reset()
	runUninstall(launchFlags{uninstall: true, purge: true}, d, 8080, func(int) bool { return true }, strings.NewReader(""), false, &out, now)
	if _, err := os.Stat(d); err != nil || !strings.Contains(out.String(), "still running") {
		t.Fatalf("moved a live folder: %s", out.String())
	}
}

func TestLocalNetworkNotice(t *testing.T) {
	clearNotice(noticeLocalNetwork)
	line := `2026/12/08 10:00:00 [P1S] connect failed: dial tcp 192.168.1.40:8883: connect: no route to host`
	noteLogLineForLocalNetwork("linux", line)
	if len(currentNotices()) != 0 {
		t.Fatal("raised off macOS")
	}
	noteLogLineForLocalNetwork("darwin", `dial tcp 93.184.216.34:443: connect: no route to host`)
	if len(currentNotices()) != 0 {
		t.Fatal("raised for a public address")
	}
	noteLogLineForLocalNetwork("darwin", line)
	n := currentNotices()
	if len(n) != 1 || n[0].Text != "Local Network access denied. Allow FoxTrack Bridge in System Settings, Privacy & Security, Local Network." {
		t.Fatalf("%+v", n)
	}
	clearNotice(noticeLocalNetwork)
}

func TestSeedFromLegacyCache(t *testing.T) {
	root := t.TempDir()
	oldDir, newDir := filepath.Join(root, "old"), filepath.Join(root, "new")
	os.MkdirAll(oldDir, 0o755)
	os.WriteFile(filepath.Join(oldDir, "abc.3mf"), []byte("data"), 0o600)
	newPath := filepath.Join(newDir, "abc.3mf")

	seedFromLegacyCache(oldDir, newDir, newPath)
	if b, err := os.ReadFile(newPath); err != nil || string(b) != "data" {
		t.Fatalf("not copied: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldDir, "abc.3mf")); err != nil {
		t.Fatal("old file was moved or deleted")
	}
	// A newer copy is never overwritten.
	os.WriteFile(newPath, []byte("fresh"), 0o600)
	seedFromLegacyCache(oldDir, newDir, newPath)
	if b, _ := os.ReadFile(newPath); string(b) != "fresh" {
		t.Fatal("overwrote the new copy")
	}
	seedFromLegacyCache(newDir, newDir, newPath) // same dir: no-op, no panic
}

func TestVirtualIfaceSkipsVPNAndHyperV(t *testing.T) {
	for _, n := range []string{"vEthernet (WSL)", "vEthernet (Default Switch)", "Tailscale", "ZeroTier One [8056c2e21c000001]", "utun3", "docker0"} {
		if !virtualIface(n) {
			t.Errorf("%q should be skipped", n)
		}
	}
	for _, n := range []string{"Ethernet", "Wi-Fi", "en0", "eth0", "wlan0"} {
		if virtualIface(n) {
			t.Errorf("%q should be scanned", n)
		}
	}
}
