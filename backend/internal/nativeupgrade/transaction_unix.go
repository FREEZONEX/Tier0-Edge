//go:build darwin || linux

package nativeupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func checkProgramTreeEntry(path string) error { return safeResolved(path) }

func LockTransaction(dataRoot string) (func(), error) {
	f, e := os.OpenFile(filepath.Join(dataRoot, "state", "program-upgrade.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		f.Close()
		return nil, e
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}
func syncDirectory(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
func inheritFileOwner(f *os.File, parent string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	info, e := os.Stat(parent)
	if e != nil {
		return e
	}
	owner := info.Sys().(*syscall.Stat_t)
	return f.Chown(int(owner.Uid), int(owner.Gid))
}
func canRestoreLedger() bool { return os.Geteuid() != 0 }
func syncProgramFile(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	return errors.Join(f.Sync(), f.Close())
}
