//go:build !windows

package startup

// Stubs so the Windows-only functions are satisfied on non-Windows builds.
func enableWindows(_ string) error       { return nil }
func disableWindows() error              { return nil }
func isEnabledWindows() bool             { return false }
func storedExeWindows() string           { return "" }
func storedBackgroundWindows() bool      { return false }
func storedValueWindows() (string, bool) { return "", false }
func removeAllWindows() error            { return nil }
