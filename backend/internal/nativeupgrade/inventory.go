package nativeupgrade

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

// Unknown user files must never be silently absorbed into a program snapshot
// that will later be pruned. Their presence requires explicit operator action.
func CheckProgramInventory(program string) error {
	manifest, _, err := manifestAt(program)
	if err != nil {
		return err
	}
	if len(manifest.Files) == 0 {
		return errors.New("UPGRADE_PROGRAM_INVENTORY_MISSING")
	}
	return filepath.WalkDir(program, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.Type().IsRegular() {
			return errors.New("UPGRADE_PROGRAM_SPECIAL_FILE")
		}
		rel, e := filepath.Rel(program, path)
		if e != nil {
			return e
		}
		name := filepath.ToSlash(rel)
		if name == "package.json" || name == "FILES.txt" || name == ".installation.json" {
			return nil
		}
		if _, ok := manifest.Files[name]; !ok {
			return errors.New("UPGRADE_UNMANAGED_PROGRAM_FILES")
		}
		return nil
	})
}

func verifyManifestFiles(program string, files map[string]string) error {
	if runtime.GOOS == "windows" {
		return verifyWindowsManifestFiles(program, files)
	}
	root, err := filepath.EvalSymlinks(program)
	if err != nil {
		return upgradeError("UPGRADE_PAYLOAD_INVALID")
	}
	for name, expected := range files {
		if !filepath.IsLocal(filepath.FromSlash(name)) || !validSHA(expected) {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
		path := filepath.Join(program, filepath.FromSlash(name))
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
		relative, err := filepath.Rel(root, resolved)
		if err != nil || !filepath.IsLocal(relative) {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
		got, err := digestFile(path)
		if err != nil || got != expected {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
	}
	return nil
}

func verifyWindowsManifestFiles(program string, files map[string]string) error {
	if err := safeResolved(program); err != nil {
		return upgradeError("UPGRADE_PAYLOAD_INVALID")
	}
	verified := 0
	err := filepath.WalkDir(program, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = checkProgramTreeEntry(path); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(program, path)
		if err != nil {
			return err
		}
		expected, listed := files[filepath.ToSlash(relative)]
		if !listed {
			return nil
		}
		if !entry.Type().IsRegular() || !validSHA(expected) {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
		digest, err := digestFile(path)
		if err != nil || digest != expected {
			return upgradeError("UPGRADE_PAYLOAD_INVALID")
		}
		verified++
		return nil
	})
	if err != nil || verified != len(files) {
		return upgradeError("UPGRADE_PAYLOAD_INVALID")
	}
	return nil
}
