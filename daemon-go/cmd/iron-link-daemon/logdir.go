// The daemon's log directory: where the rotating files (internal/logs) go,
// chosen once at start.
//
//	IRON_LINK_LOG_DIR            explicit override (dev runs, tests) — used
//	                             as-is; when unusable the daemon keeps memory
//	                             only rather than writing somewhere unexpected
//	the system dir               Linux /var/log/iron-link, macOS
//	                             /Library/Logs/iron-link, Windows
//	                             %ProgramData%\iron-link\logs — only tried when
//	                             running as root / elevated
//	a per-user state dir         the fallback for a non-root dev run
//	(none)                       memory + stderr only
//
// The logs carry the user's browsing history (domains, addresses), so the
// directory is 0750 and the files 0640 (Windows: SYSTEM + Administrators
// only); clients download them through the daemon (log_files / log_read).
package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"ironlink/daemon/internal/logs"
)

// logDirEnv overrides the log directory.
const logDirEnv = "IRON_LINK_LOG_DIR"

// openDaemonLogger builds the daemon's logger (gate at info until the
// settings are read) over the first usable log directory. note, when set,
// explains a fallback; the caller logs it once the logger is up.
func openDaemonLogger(tee io.Writer) (lg *logs.Logger, note string) {
	open := func(dir string) (*logs.Logger, error) {
		return logs.New(logs.Options{Dir: dir, Level: logs.LevelInfo, Tee: tee})
	}
	memory := func() *logs.Logger {
		lg, _ := logs.New(logs.Options{Level: logs.LevelInfo, Tee: tee})
		return lg
	}

	if dir := os.Getenv(logDirEnv); dir != "" {
		if err := prepareLogDir(dir); err != nil {
			return memory(), fmt.Sprintf("log dir %s (%s) is unusable, keeping logs in memory only: %v", dir, logDirEnv, err)
		}
		lg, err := open(dir)
		if err != nil {
			return memory(), fmt.Sprintf("log dir %s (%s) is unusable, keeping logs in memory only: %v", dir, logDirEnv, err)
		}
		return lg, ""
	}

	var reasons []string
	if dir, err := systemLogDir(); err != nil {
		reasons = append(reasons, err.Error())
	} else if err := prepareSystemLogDir(dir); err != nil {
		reasons = append(reasons, fmt.Sprintf("%s: %v", dir, err))
	} else if lg, err := open(dir); err != nil {
		reasons = append(reasons, fmt.Sprintf("%s: %v", dir, err))
	} else {
		return lg, ""
	}

	if dir, err := userLogDir(); err != nil {
		reasons = append(reasons, err.Error())
	} else if err := prepareLogDir(dir); err != nil {
		reasons = append(reasons, fmt.Sprintf("%s: %v", dir, err))
	} else if lg, err := open(dir); err != nil {
		reasons = append(reasons, fmt.Sprintf("%s: %v", dir, err))
	} else {
		return lg, "system log dir not used (" + strings.Join(reasons, "; ") + "); logging to the per-user dir " + dir
	}
	return memory(), "no usable log dir (" + strings.Join(reasons, "; ") + "); keeping logs in memory only"
}

// stderrTee is where recorded lines are echoed besides the files: stderr when
// it is a terminal or the systemd journal (JOURNAL_STREAM), nothing otherwise
// — a service's stderr redirected to a file (launchd, the Windows service's
// crash capture) would grow without bound and duplicate the rotating files.
func stderrTee() io.Writer {
	if os.Getenv("JOURNAL_STREAM") != "" {
		return os.Stderr
	}
	if fi, err := os.Stderr.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return os.Stderr
	}
	return nil
}

// buildTags is the -tags the binary was built with, for the start line.
func buildTags() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "-tags" {
				return s.Value
			}
		}
	}
	return "none"
}

// platform is GOOS/GOARCH, for the start line.
func platform() string { return runtime.GOOS + "/" + runtime.GOARCH }
