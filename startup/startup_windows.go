//go:build windows

package startup

import (
	"golang.org/x/sys/windows/registry"
)

const regKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const appName = "FoxTrackBridge"

func enableWindows(exe string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, regKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(appName, windowsCommand(exe))
}

func disableWindows() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, regKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(appName); err != nil && err != registry.ErrNotExist {
		return err
	}
	return nil
}

func storedValueWindows() (string, bool) {
	k, err := registry.OpenKey(registry.CURRENT_USER, regKey, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	v, _, err := k.GetStringValue(appName)
	return v, err == nil
}

func isEnabledWindows() bool {
	_, ok := storedValueWindows()
	return ok
}

func storedExeWindows() string {
	v, _ := storedValueWindows()
	exe, _ := parseWindowsCommand(v)
	return exe
}

func storedBackgroundWindows() bool {
	v, _ := storedValueWindows()
	_, bg := parseWindowsCommand(v)
	return bg
}
