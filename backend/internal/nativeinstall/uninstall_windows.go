package nativeinstall

import (
	"backend/internal/runtimeenv"
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/windows/registry"
)

const RetainedMarker = ".tier0-uninstalled"
const uninstallRegistryPath = `Software\Microsoft\Windows\CurrentVersion\Uninstall`
const registrationPrefix = "Tier0Native-"

func registrationPath(root string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	return uninstallRegistryPath + `\` + registrationPrefix + hex.EncodeToString(sum[:12])
}

// Register is called only for the final installation, never an upgrade stage.
func Register(root string) error {
	if err := CheckRoot(root); err != nil {
		return err
	}
	program := ProgramDir(root)
	raw, err := os.ReadFile(filepath.Join(program, "package.json"))
	if err != nil {
		return err
	}
	var m struct {
		PackageVersion string                  `json:"packageVersion"`
		Distribution   runtimeenv.Distribution `json:"distribution"`
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		return err
	}
	identity, err := runtimeenv.ReadArtifactIdentity(filepath.Join(program, "Uninstall.exe"))
	if err != nil {
		return err
	}
	if identity != m.Distribution.Identity || identity != runtimeenv.Identity() || !runtimeenv.ValidPackageVersion(m.Distribution.ProductVersion, m.PackageVersion) {
		return errors.New("卸载登记与安装身份不匹配")
	}
	key, _, err := registry.CreateKey(registry.CURRENT_USER, registrationPath(root), registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	for name, value := range map[string]string{
		"DisplayName": runtimeenv.ProductName(), "DisplayVersion": "v" + m.PackageVersion, "Publisher": "Tier0",
		"InstallLocation": root, "DisplayIcon": filepath.Join(program, "tier0.ico"),
		"UninstallString": `"` + filepath.Join(program, "Uninstall.exe") + `"`,
	} {
		if err = key.SetStringValue(name, value); err != nil {
			return err
		}
	}
	if err = key.SetDWordValue("NoModify", 1); err != nil {
		return err
	}
	if err = key.SetDWordValue("NoRepair", 1); err != nil {
		return err
	}
	if err = EnsureShortcuts(root); err != nil {
		log.Printf("Windows launch shortcuts: %v", err)
	}
	return nil
}

func RegisteredRoots() ([]string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, uninstallRegistryPath, registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer key.Close()
	names, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return nil, err
	}
	var roots []string
	for _, name := range names {
		if !strings.HasPrefix(name, registrationPrefix) {
			continue
		}
		path := uninstallRegistryPath + `\` + name
		entry, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		root, _, err := entry.GetStringValue("InstallLocation")
		entry.Close()
		if err == nil && strings.EqualFold(path, registrationPath(root)) && CheckRoot(root) == nil {
			roots = append(roots, root)
		}
	}
	sort.Strings(roots)
	return roots, nil
}

func unregister(root string) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, registrationPath(root), registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	location, _, err := key.GetStringValue("InstallLocation")
	key.Close()
	if err != nil {
		return err
	}
	if !strings.EqualFold(location, root) {
		return errors.New("卸载登记的安装目录不匹配")
	}
	return registry.DeleteKey(registry.CURRENT_USER, registrationPath(root))
}

// Only inventory-owned program files may be removed. Never traverse data or
// recursively delete directories: unknown user files must survive uninstall.
func programFile(name string) bool {
	name = filepath.FromSlash(name)
	if !filepath.IsLocal(name) || strings.ContainsAny(name, ":\x00") || filepath.Clean(name) != name {
		return false
	}
	top := strings.ToLower(strings.Split(name, string(filepath.Separator))[0])
	switch top {
	case "backend", "postgres", "node", "nats", "opcua", "mqtt", "web", "licenses":
		return strings.ContainsRune(name, filepath.Separator)
	case "start.exe", "uninstall.exe", "stop.cmd", "tier0.ico", "readme.txt", "validation.md", "network.md", "size-report.json", "package.json":
		return top == strings.ToLower(name)
	}
	return false
}

func uninstallFiles(root string) ([]string, error) {
	f, err := os.Open(filepath.Join(root, "FILES.txt"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var files []string
	seen := map[string]bool{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		size, name, ok := strings.Cut(scanner.Text(), "  ")
		if _, err := strconv.ParseUint(size, 10, 64); err != nil || !ok || !programFile(name) {
			return nil, fmt.Errorf("不安全的程序清单项：%q", name)
		}
		name = filepath.FromSlash(name)
		if seen[strings.ToLower(name)] {
			return nil, errors.New("程序清单包含重复路径")
		}
		seen[strings.ToLower(name)] = true
		if err := SafePath(filepath.Join(root, name)); err != nil {
			return nil, err
		}
		if info, err := os.Lstat(filepath.Join(root, name)); err == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("程序清单项不是普通文件：%s", name)
		} else if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if name != "package.json" && name != "Uninstall.exe" {
			files = append(files, name)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !seen["start.exe"] || !seen["backend\\backend.exe"] || !seen["uninstall.exe"] || !seen["package.json"] {
		return nil, errors.New("程序文件清单不完整")
	}
	return files, nil
}

func UninstallPreflight(root string) error {
	if err := programUpgradeActive(root); err != nil {
		return err
	}
	if err := CheckRoot(root); err != nil {
		return err
	}
	program := ProgramDir(root)
	for _, name := range []string{"package.json", "FILES.txt", "Uninstall.exe"} {
		if err := SafePath(filepath.Join(program, name)); err != nil {
			return err
		}
	}
	if _, err := os.Lstat(UpdateJournal(root)); !os.IsNotExist(err) {
		return errors.New("请先恢复未完成的更新，再卸载")
	}
	distribution, err := runtimeenv.ReadDistribution(program)
	if err != nil {
		return err
	}
	if err = runtimeenv.ValidateDistribution(distribution); err != nil {
		return err
	}
	identity, err := runtimeenv.ReadArtifactIdentity(filepath.Join(program, "Uninstall.exe"))
	if err != nil {
		return err
	}
	if identity != runtimeenv.Identity() {
		return errors.New("卸载程序与本安装身份不匹配")
	}
	_, err = uninstallFiles(program)
	return err
}

func Uninstall(root string) error {
	return UninstallWithOptions(root, false)
}

func UninstallWithOptions(root string, purge bool) error {
	return UninstallWithProgress(root, purge, false, nil)
}

func UninstallWithProgress(root string, purge, allowPrompt bool, report func(int)) error {
	if report == nil {
		report = func(int) {}
	}
	unlock, err := Lock(root)
	if err != nil {
		return err
	}
	defer unlock()
	if err = UninstallPreflight(root); err != nil {
		return err
	}
	program, instance := ProgramDir(root), InstanceDir(root)
	files, err := uninstallFiles(program)
	if err != nil {
		return err
	}
	report(120)
	if _, err := os.Stat(runtimeenv.WindowsNetworkPath(instance)); err == nil {
		network, err := runtimeenv.ReadWindowsNetwork(instance)
		if err != nil {
			return err
		}
		if network.Firewall {
			next := network
			next.Firewall = false
			if err = ApplyNetworkFirewall(root, network, next, 0, allowPrompt); err != nil {
				return err
			}
			if err = SaveNetwork(instance, next); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err = os.Stat(instance); err == nil {
		if err = Stop(root); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if _, startErr := os.Lstat(filepath.Join(program, "Start.exe")); !os.IsNotExist(startErr) {
		return errors.New("运行数据目录缺失，无法确认服务已停止")
	}
	report(320)
	if !purge {
		raw, err := os.ReadFile(filepath.Join(program, "package.json"))
		if err != nil {
			return err
		}
		marker := filepath.Join(DataDir(root), RetainedMarker)
		if err = SafePath(marker); err != nil {
			return err
		}
		if err = os.WriteFile(marker, raw, 0600); err != nil {
			return err
		}
	}
	if err = removeProgramFiles(program, files); err != nil {
		return err
	}
	if runtimeenv.IsEdge() {
		if err = removeProgramBootstrap(root); err != nil {
			return err
		}
	}
	report(760)
	if purge {
		owned, err := os.OpenRoot(root)
		if err != nil {
			return err
		}
		defer owned.Close()
		if err = owned.RemoveAll("data"); err != nil {
			return err
		}
	}
	if err = unregister(root); err != nil {
		return err
	}
	if err = RemoveShortcuts(root); err != nil {
		log.Printf("Remove Windows launch shortcuts: %v", err)
	}
	report(900)
	// RemoveMarker must succeed before deleting the retry entry point.
	if err = RemoveMarker(root); err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(program, "Uninstall.exe")); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(program, "FILES.txt"))
	_ = os.Remove(filepath.Join(program, "package.json"))
	_ = os.Remove(program)
	if purge {
		_ = os.Remove(filepath.Join(root, layoutMarker))
	}
	return nil
}

func removeProgramFiles(root string, files []string) error {
	dirs := map[string]bool{}
	for _, name := range files {
		if !programFile(name) || name == "package.json" || name == "Uninstall.exe" {
			return errors.New("invalid program removal plan")
		}
		file := filepath.Join(root, name)
		if err := SafePath(file); err != nil {
			return err
		}
		if info, e := os.Lstat(file); e == nil && info.IsDir() {
			return fmt.Errorf("程序文件已变成目录：%s", name)
		}
		if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
			return err
		}
		for dir := filepath.Dir(file); dir != root; dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
	}
	ordered := make([]string, 0, len(dirs))
	for dir := range dirs {
		ordered = append(ordered, dir)
	}
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, dir := range ordered {
		_ = os.Remove(dir)
	} // Only empty directories; user files remain.
	return nil
}
