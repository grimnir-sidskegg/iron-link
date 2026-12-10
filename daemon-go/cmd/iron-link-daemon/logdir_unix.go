//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

// systemLogDir is the machine-wide log directory, used only when running as
// root (a non-root run must not create it: the later root daemon would then
// adopt a user-owned directory).
func systemLogDir() (string, error) {
	if os.Geteuid() != 0 {
		return "", errors.New("system log dir needs root")
	}
	if runtime.GOOS == "darwin" {
		return "/Library/Logs/iron-link", nil
	}
	return "/var/log/iron-link", nil
}

func prepareSystemLogDir(dir string) error { return prepareLogDir(dir) }

// userLogDir is the per-user fallback: ~/Library/Logs/iron-link on macOS,
// $XDG_STATE_HOME/iron-link/logs (default ~/.local/state) elsewhere.
func userLogDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Logs", "iron-link"), nil
	}
	if x := os.Getenv("XDG_STATE_HOME"); x != "" {
		return filepath.Join(x, "iron-link", "logs"), nil
	}
	return filepath.Join(home, ".local", "state", "iron-link", "logs"), nil
}

// logDirMode keeps the logs (browsing history) away from other users.
const logDirMode = 0o750

// prepareLogDir creates dir (0750) or accepts an existing real directory,
// tightening its mode when this process owns it.
func prepareLogDir(dir string) error {
	if err := os.MkdirAll(dir, logDirMode); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Geteuid() && fi.Mode().Perm() != logDirMode {
		if err := os.Chmod(dir, logDirMode); err != nil {
			return err
		}
	}
	return nil
}

// openCrashLog is Windows-only (the service's stderr capture); elsewhere the
// service manager owns stderr (the journal, launchd's StandardErrorPath).
func openCrashLog() *os.File { return nil }
