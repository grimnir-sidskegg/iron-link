//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"ironlink/daemon/internal/securedir"
)

// systemLogDir is %ProgramData%\iron-link\logs, used only when elevated
// (the service runs as LocalSystem): an unelevated run creating it would
// leave a user-owned directory the protected-DACL check then refuses — for
// the updates directory beside it too.
func systemLogDir() (string, error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return "", errors.New("system log dir needs an elevated process")
	}
	programData := os.Getenv("ProgramData")
	if programData == "" {
		return "", errors.New("ProgramData environment variable is not set")
	}
	return filepath.Join(programData, "iron-link", "logs"), nil
}

// prepareSystemLogDir creates %ProgramData%\iron-link (the updates DACL:
// Users may read) and its logs subdirectory under a protected
// SYSTEM + Administrators-only DACL, with the squat / reparse-point /
// ownership checks of securedir.
func prepareSystemLogDir(dir string) error {
	if err := securedir.CreateProtectedDir(filepath.Dir(dir), securedir.UsersReadSDDL); err != nil {
		return err
	}
	return securedir.CreateProtectedDir(dir, securedir.AdminOnlySDDL)
}

// userLogDir is the per-user fallback: %LocalAppData%\iron-link\logs.
func userLogDir() (string, error) {
	dir, err := os.UserCacheDir() // %LocalAppData%
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "iron-link", "logs"), nil
}

func prepareLogDir(dir string) error { return os.MkdirAll(dir, 0o750) }

// crashLogMax bounds crash.log: it only ever holds Go runtime fatal errors
// and the last words of a failed start, but it is appended across restarts.
const crashLogMax = 1 << 20

// openCrashLog opens <system log dir>\crash.log for the service's stderr
// (Go runtime panics are written to STD_ERROR_HANDLE, not through the
// logger), truncating it once it outgrew crashLogMax. nil when the system
// log dir is unusable — the caller then keeps the service's null stderr.
func openCrashLog() *os.File {
	dir, err := systemLogDir()
	if err != nil || prepareSystemLogDir(dir) != nil {
		return nil
	}
	path := filepath.Join(dir, "crash.log")
	flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if fi, err := os.Stat(path); err == nil && fi.Size() > crashLogMax {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(path, flags, 0o640)
	if err != nil {
		return nil
	}
	return f
}
