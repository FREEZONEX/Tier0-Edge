package nativeupgrade

import (
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
)

func LockTransaction(dataRoot string) (func(), error) {
	f, e := os.OpenFile(filepath.Join(dataRoot, "state", "program-upgrade.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	o := &windows.Overlapped{}
	if e = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, o); e != nil {
		f.Close()
		return nil, e
	}
	return func() { _ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, o); _ = f.Close() }, nil
}

// Windows does not support directory fsync; the file is flushed before the
// atomic same-volume MoveFileEx used by os.Rename.
func syncDirectory(string) error              { return nil }
func inheritFileOwner(*os.File, string) error { return nil }
func canRestoreLedger() bool                  { return true }

// WalkDir validates each directory before its contents. The root has already
// been resolved, so checking each entry can reject reparse points in one call.
func checkProgramTreeEntry(path string) error {
	if volume := filepath.VolumeName(path); len(volume) == 2 && volume[1] == ':' {
		path = `\\?\` + path
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attributes, err := windows.GetFileAttributes(name)
	if err != nil {
		return err
	}
	if attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("UPGRADE_LINKED_PATH")
	}
	return nil
}

func syncProgramFile(path string) error {
	f, e := os.OpenFile(path, os.O_RDWR, 0)
	if e != nil {
		return e
	}
	return errors.Join(f.Sync(), f.Close())
}
