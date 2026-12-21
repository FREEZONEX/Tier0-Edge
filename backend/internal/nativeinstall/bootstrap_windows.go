package nativeinstall

import (
	"backend/internal/nativeupgrade"
	"backend/internal/runtimeenv"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// ProvisionProgramBootstrap creates the stable same-user recovery entry outside
// program/. It is not an OS service and does not carry an authorization token.
func ProvisionProgramBootstrap(root string) error {
	if err := CheckRoot(root); err != nil {
		return err
	}
	destination := filepath.Join(root, "Tier0.exe")
	if err := SafePath(destination); err != nil {
		return err
	}
	if _, err := os.Stat(destination); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	source, err := os.Open(filepath.Join(ProgramDir(root), "Start.exe"))
	if err != nil {
		return err
	}
	defer source.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, source)
	if err == nil {
		err = out.Sync()
	}
	err = errors.Join(err, out.Close())
	if err != nil {
		_ = os.Remove(destination)
	}
	return err
}
func programUpgradeActive(root string) error {
	t, err := nativeupgrade.ReadTransaction(InstanceDir(root))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if t.Active() {
		return errors.New("UPGRADE_BUSY")
	}
	return nil
}
func removeProgramBootstrap(root string) error {
	file := filepath.Join(root, "Tier0.exe")
	if err := SafePath(file); err != nil {
		return err
	}
	if _, err := os.Stat(file); os.IsNotExist(err) {
		return nil
	}
	id, err := runtimeenv.ReadArtifactIdentity(file)
	if err != nil || id != runtimeenv.Identity() {
		return errors.New("UPGRADE_BOOTSTRAP_IDENTITY_MISMATCH")
	}
	return os.Remove(file)
}
