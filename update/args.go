package update

import (
	"os"
	"strings"
)

// relaunchArgs are the arguments the updated Bridge is started with: the same
// as this run, so --data-dir, --port and --background survive an update.
// --reset-password, --uninstall and --purge never reach here (they exit before
// the server starts), but they are dropped anyway: an update must never clear
// the password or remove the Bridge.
func relaunchArgs() []string {
	var out []string
	for _, a := range os.Args[1:] {
		switch a {
		case "--reset-password", "-reset-password", "--uninstall", "-uninstall", "--purge", "-purge":
			continue // one-shot actions that exit; never repeat them on restart
		}
		out = append(out, a)
	}
	return out
}

// windowsArg quotes one argument for a Windows command line (the rules
// CommandLineToArgvW reads back): wrapped in double quotes, a quote escaped
// with a backslash, and backslashes doubled only where they precede a quote.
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
	b.WriteString(strings.Repeat(`\`, slashes)) // before the closing quote
	b.WriteByte('"')
	return b.String()
}

// batchArgs joins args for a line in a .bat file: each quoted for the command
// line, and every % doubled so cmd.exe does not expand it as a variable.
func batchArgs(args []string) string {
	var parts []string
	for _, a := range args {
		parts = append(parts, strings.ReplaceAll(windowsArg(a), "%", "%%"))
	}
	return strings.Join(parts, " ")
}

// shellArg quotes one argument for /bin/sh: single quotes, with an embedded
// single quote written as '\”.
func shellArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellArgs joins args for a /bin/sh command line.
func shellArgs(args []string) string {
	var parts []string
	for _, a := range args {
		parts = append(parts, shellArg(a))
	}
	return strings.Join(parts, " ")
}
