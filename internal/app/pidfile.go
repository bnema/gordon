package app

import (
	"os"
	"strconv"

	"bnema.dev/zerowrap"
)

// createPidFile writes the PID of the daemon to its owner-only runtime
// directory. It returns the path, or "" when the file could not be written.
func createPidFile(log zerowrap.Logger) string {
	path, err := runtimeFile("gordon.pid")
	if err == nil {
		err = writeRuntimeFile(path, []byte(strconv.Itoa(os.Getpid())))
	}
	if err != nil {
		log.Warn().Err(err).Msg("failed to create PID file")
		return ""
	}
	log.Debug().Str("pid_file", path).Msg("created PID file")
	return path
}

// removePidFile removes the PID file.
func removePidFile(pidFile string, log zerowrap.Logger) {
	if err := os.Remove(pidFile); err != nil {
		log.Warn().Err(err).Str("pid_file", pidFile).Msg("failed to remove PID file")
		return
	}
	log.Debug().Str("pid_file", pidFile).Msg("removed PID file")
}
