//go:build windows

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"ironlink/daemon/internal/securedir"
)

// updatesDirSDDL is the protected DACL for the download directory: SYSTEM
// and Administrators full control, Users read+execute (0x1200a9 =
// FILE_GENERIC_READ | FILE_GENERIC_EXECUTE), inheritance blocked (P). The
// unprivileged client must be able to read and launch a daemon-downloaded
// installer but never replace it (closes the TOCTOU between the daemon's
// download and the client's launch). No owner clause: the creator (SYSTEM
// for the service, Administrators for an elevated dev run) becomes the
// owner, and both pass the pre-existing-directory check below.
const updatesDirSDDL = securedir.UsersReadSDDL

// UpdatesDir resolves (and creates on first use) the artifact download
// directory. On Windows that is %ProgramData%\iron-link\updates under the
// protected DACL above — NOT the config root, which lives in a
// user-writable profile; the argument exists for signature parity with
// the non-Windows implementation and is ignored.
func UpdatesDir(_ string) (string, error) {
	programData := os.Getenv("ProgramData")
	if programData == "" {
		return "", errors.New("update: ProgramData environment variable is not set")
	}
	parent := filepath.Join(programData, "iron-link")
	dir := filepath.Join(parent, "updates")
	if err := createProtectedDir(parent); err != nil {
		return "", err
	}
	if err := createProtectedDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// createProtectedDir creates path under the protected updates DACL; the
// hardening (squat, reparse-point and ownership checks, the re-stamp) lives
// in securedir, shared with the log directory.
func createProtectedDir(path string) error {
	if err := securedir.CreateProtectedDir(path, updatesDirSDDL); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	return nil
}
