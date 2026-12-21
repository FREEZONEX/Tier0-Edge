package nativeupgrade

import (
	"errors"
	"os"
	"path/filepath"
)

// This is a conservative program-only staging budget, not a data backup. An
// unusually larger new payload can still fail extraction safely before stop.
func RequireProgramSpace(program string, packageSize int64) error {
	if err := CheckProgramInventory(program); err != nil {
		return err
	}
	return requireProgramSpace(program, packageSize)
}
func requireProgramSpace(program string, packageSize int64) error {
	var size uint64
	err := filepath.WalkDir(program, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() {
			return errors.New("UPGRADE_PROGRAM_SPECIAL_FILE")
		}
		size += uint64(info.Size())
		return nil
	})
	if err != nil {
		return err
	}
	if packageSize < 0 {
		return errors.New("UPGRADE_PACKAGE_INVALID")
	}
	free, err := programFreeBytes(filepath.Dir(program))
	if err != nil {
		return err
	}
	if free < size+uint64(packageSize)+(512<<20) {
		return errors.New("UPGRADE_INSUFFICIENT_SPACE")
	}
	return nil
}
func RequireCommitSpace(program string) error {
	free, e := programFreeBytes(filepath.Dir(program))
	if e != nil {
		return e
	}
	if free < 256<<20 {
		return errors.New("UPGRADE_INSUFFICIENT_SPACE")
	}
	return nil
}
