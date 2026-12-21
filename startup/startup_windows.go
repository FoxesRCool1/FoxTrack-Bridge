//go:build windows

package startup

import (
	"strings"

	"golang.org/x/sys/windows/registry"
)

const regKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const appName = "FoxTrackBridge"

// regValueName is the Run value: one per data folder (see SetInstance).
func regValueName() string {
	key, _ := instance()
	return appName + key
}

func enableWindows(exe string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, regKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(regValueName(), windowsCommand(exe))
}

func disableWindows() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, regKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(regValueName()); err != nil && err != registry.ErrNotExist {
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
	v, _, err := k.GetStringValue(regValueName())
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

// removeAllWindows deletes every Run value this app wrote: the default one and
// those of Bridges on their own data folders (FoxTrackBridge-<hash>).
func removeAllWindows() error {
	k, err := registry.OpenKey(registry.CURRENT_USER, regKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	names, err := k.ReadValueNames(-1)
	if err != nil {
		return err
	}
	for _, n := range names {
		if n == appName || strings.HasPrefix(n, appName+"-") {
			if err := k.DeleteValue(n); err != nil && err != registry.ErrNotExist {
				return err
			}
		}
	}
	return nil
}
