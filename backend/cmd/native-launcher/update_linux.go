package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func applyNativeUpdate(program, root, file, _ string, version string, revision uint32) error {
	current, err := filepath.EvalSymlinks("/etc/tier0-edge/current")
	if err != nil || current != program {
		return errors.New("update must run from the registered Tier0 Edge system installation")
	}
	raw, err := os.ReadFile(filepath.Join(program, ".installation.json"))
	if err != nil {
		return err
	}
	var installation struct {
		DataRoot      string
		SystemService bool
	}
	if err = json.Unmarshal(raw, &installation); err != nil || !installation.SystemService || !filepath.IsAbs(root) || installation.DataRoot != root {
		return errors.New("update data directory does not match this system installation")
	}
	reportUpdate("upgrade_install")
	expected := fmt.Sprintf("%s:%d", version, revision)
	if err = updateCommand("bash", file, "--data-dir", root, "--upgrade-from", program, "--expected-release", expected); err != nil {
		return fmt.Errorf("installation failed; see %s and preserve the existing installation and upgrade backup: %w", root, err)
	}
	return nil
}
