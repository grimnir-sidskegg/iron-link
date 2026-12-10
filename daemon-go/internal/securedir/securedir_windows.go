//go:build windows

package securedir

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// SDDL strings for CreateProtectedDir. Both grant SYSTEM and Administrators
// full control and block inheritance from %ProgramData% (P), whose defaults
// let ordinary users create files.
const (
	// UsersReadSDDL adds Users read+execute (0x1200a9 = FILE_GENERIC_READ |
	// FILE_GENERIC_EXECUTE): the unprivileged client may read and launch
	// what the daemon put there, never replace it.
	UsersReadSDDL = "D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"
	// AdminOnlySDDL grants nobody else anything: for data the client only
	// ever receives through the daemon (the logs).
	AdminOnlySDDL = "D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
)

// CreateProtectedDir creates path with the DACL of sddl. A pre-existing path
// is accepted only when it is a real directory (not a reparse point) owned by
// SYSTEM or Administrators — anything else could have been squatted by an
// unprivileged user before the first elevated run, since %ProgramData% lets
// ordinary users create subdirectories. An accepted pre-existing directory is
// then re-stamped with the same DACL: ownership proves who created it, not
// what ACL it carries — a directory made by an installer or an older build
// inherits the user-writable %ProgramData% defaults. No owner clause in the
// SDDL: the creator (SYSTEM for the service, Administrators for an elevated
// dev run) becomes the owner, and both pass the pre-existing check.
func CreateProtectedDir(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return fmt.Errorf("parse SDDL for %s: %w", path, err)
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	err = windows.CreateDirectory(name, sa)
	if err == nil {
		return nil
	}
	if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("create %s: %w", path, err)
	}
	// Open ONE handle and run every check plus the DACL stamp through it.
	// Name-based check-then-set would race: the directory could be swapped
	// for a junction between the check and the stamp, and a path-based
	// SetNamedSecurityInfo follows the junction — SYSTEM would then rewrite
	// the DACL of an attacker-chosen tree. FILE_FLAG_OPEN_REPARSE_POINT
	// pins the object itself, never a reparse target.
	h, err := windows.CreateFile(name,
		windows.READ_CONTROL|windows.WRITE_DAC,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer windows.CloseHandle(h)
	if err := checkExistingDir(h, path); err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read DACL for %s: %w", path, err)
	}
	err = windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil)
	if err != nil {
		return fmt.Errorf("set protected DACL on %s: %w", path, err)
	}
	return nil
}

func checkExistingDir(h windows.Handle, path string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return fmt.Errorf("%s exists and is not a directory", path)
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s is a reparse point; refusing to use it", path)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read owner of %s: %w", path, err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read owner of %s: %w", path, err)
	}
	if !owner.IsWellKnown(windows.WinLocalSystemSid) && !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return fmt.Errorf("%s is owned by %s, not SYSTEM or Administrators; refusing to use it", path, owner)
	}
	return nil
}
