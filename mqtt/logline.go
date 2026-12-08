package mqtt

import (
	"fmt"
	"log"

	"foxtrack-bridge/internal/logging"
)

// reportLineWanted decides whether a Bambu report earns a log line: the state
// or file changed, the alarm set changed, or it is the first report after a
// connect. With the debug switch on every report is logged.
func reportLineWanted(prevStatus, status, prevFile, file string, alarmsChanged, firstAfterConnect bool) bool {
	return logging.Debug() || firstAfterConnect || alarmsChanged ||
		prevStatus != status || prevFile != file
}

var repeatLimiter = logging.NewLimiter()

// logLimited logs a line that can repeat every few seconds. Identical lines
// pass three times a minute; the rest are counted and reported once a minute.
func logLimited(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	ok, summary := repeatLimiter.Allow(line)
	if summary != "" {
		log.Print(summary)
	}
	if ok {
		log.Print(line)
	}
}
