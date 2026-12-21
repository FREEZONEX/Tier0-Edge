package nativeinstall

import (
	"backend/internal/product"
	"backend/internal/runtimeenv"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const layoutMarker = ".tier0-native.json"

func ProgramDir(root string) string { return filepath.Join(root, "program") }
func DataDir(root string) string    { return filepath.Join(root, "data") }

// A cold snapshot of the mutable instance can be restored with one rename.
func InstanceDir(root string) string { return filepath.Join(DataDir(root), "instance") }

func UpdateJournal(root string) string { return filepath.Join(root, ".tier0-update.json") }

func CheckRootPath(root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || filepath.Dir(root) == root {
		return errors.New("请选择独立的本机安装目录")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.EqualFold(home, root) {
		return errors.New("请选择用户主目录下的独立安装目录")
	}
	return SafePath(root)
}

func MarkRoot(root string) error {
	raw, err := json.Marshal(runtimeenv.Identity())
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(root, layoutMarker), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	return errors.Join(err, f.Close())
}

func CheckRoot(root string) error {
	if err := CheckRootPath(root); err != nil {
		return err
	}
	marker := filepath.Join(root, layoutMarker)
	for _, path := range []string{marker, ProgramDir(root), InstanceDir(root)} {
		if err := SafePath(path); err != nil {
			return err
		}
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		return err
	}
	want := runtimeenv.Identity()
	var actual product.Identity
	if err = json.Unmarshal(raw, &actual); err != nil || actual != want {
		return errors.New("安装目录的产品或平台不匹配")
	}
	return nil
}

func RootFromProgram(program string) (string, error) {
	root := filepath.Dir(program)
	if !strings.EqualFold(program, ProgramDir(root)) {
		return "", errors.New("请从安装目录的 program 文件夹运行")
	}
	return root, CheckRoot(root)
}
