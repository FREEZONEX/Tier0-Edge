package nativeinstall

import (
	"backend/internal/runtimeenv"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func CheckNetwork(root string, desired runtimeenv.WindowsNetwork, running *runtimeenv.WindowsNetwork) error {
	if err := desired.Validate(); err != nil {
		return err
	}
	var ports struct{ Offset int }
	raw, err := os.ReadFile(filepath.Join(root, "state", "ports.json"))
	if err == nil {
		if err := json.Unmarshal(raw, &ports); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, port := range runtimeenv.NativeServicePorts() {
		if port == runtimeenv.NativeDefaultHTTPPort {
			continue
		}
		value, _ := strconv.Atoi(port)
		if value+ports.Offset == desired.Port {
			return fmt.Errorf("平台端口 %d 与本实例内部服务端口冲突", desired.Port)
		}
	}
	hosts := []string{runtimeenv.NativeWindowsHTTPHost}
	if desired.IP != "" {
		hosts = append(hosts, desired.IP)
	}
	for _, host := range hosts {
		if running != nil && running.Port == desired.Port && (host == runtimeenv.NativeWindowsHTTPHost || host == running.IP) {
			continue
		}
		address := net.JoinHostPort(host, strconv.Itoa(desired.Port))
		listener, err := net.Listen("tcp4", address)
		if err != nil {
			return fmt.Errorf("无法监听 %s：%w", address, err)
		}
		listener.Close()
	}
	return nil
}

func SaveNetwork(root string, config runtimeenv.WindowsNetwork) error {
	path := runtimeenv.WindowsNetworkPath(root)
	if err := SafePath(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".network-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(config)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func ApplyNetworkFirewall(root string, before, after runtimeenv.WindowsNetwork, owner uintptr, allowPrompt bool) error {
	if !before.Firewall && !after.Firewall || before.Firewall && after.Firewall && before.IP == after.IP && before.Port == after.Port {
		return nil
	}
	program := filepath.Join(ProgramDir(root), "backend", "backend.exe")
	if err := SafePath(program); err != nil {
		return err
	}
	if after.Firewall {
		if err := after.Validate(); err != nil {
			return err
		}
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(root))))
	name := fmt.Sprintf("name=Tier0 Native %x", sum[:12])
	scope := []string{"dir=in", "protocol=TCP", "program=" + program}
	args := []string{"advfirewall", "firewall"}
	if after.Firewall {
		if before.Firewall {
			args = append(args, "set", "rule", name, "dir=in", "new")
		} else {
			args = append(args, "add", "rule", name)
		}
		args = append(args, scope...)
		args = append(args, "localip="+after.IP, "localport="+strconv.Itoa(after.Port), "remoteip=localsubnet", "profile=private,domain", "action=allow", "enable=yes")
	} else {
		args = append(args, "delete", "rule", name)
		args = append(args, scope...)
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	netsh := filepath.Join(systemDir, "netsh.exe")
	if windows.GetCurrentProcessToken().IsElevated() {
		cmd := exec.Command(netsh, args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("应用 Windows 防火墙规则：%w (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if !allowPrompt {
		return errors.New("移除此实例的防火墙规则需要管理员权限")
	}
	return runElevatedFirewall(netsh, args, owner)
}

func runElevatedFirewall(executable string, args []string, owner uintptr) error {
	type shellExecuteInfo struct {
		size, mask              uint32
		owner                   uintptr
		verb, file, params, dir *uint16
		show                    int32
		instance, idList        uintptr
		class                   *uint16
		classKey                uintptr
		hotKey                  uint32
		icon                    uintptr
		process                 windows.Handle
	}
	const keepProcess, synchronous = 0x40, 0x100
	info := shellExecuteInfo{
		mask: keepProcess | synchronous, owner: owner,
		verb: windows.StringToUTF16Ptr("runas"), file: windows.StringToUTF16Ptr(executable),
		params: windows.StringToUTF16Ptr(windows.ComposeCommandLine(args)),
	}
	info.size = uint32(unsafe.Sizeof(info))
	ok, _, err := windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteExW").Call(uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		return fmt.Errorf("Windows 防火墙未授权或无法启动：%w", err)
	}
	if info.process == 0 {
		return errors.New("无法取得防火墙操作结果")
	}
	defer windows.CloseHandle(info.process)
	wait, err := windows.WaitForSingleObject(info.process, windows.INFINITE)
	if err != nil || wait != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("等待防火墙操作失败：%v", err)
	}
	var code uint32
	if err := windows.GetExitCodeProcess(info.process, &code); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("Windows 防火墙规则未生效，退出码 %d", code)
	}
	return nil
}
