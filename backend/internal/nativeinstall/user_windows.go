package nativeinstall

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ErrPrivilegedUser 表示当前 Windows 令牌不能运行原生服务。
var ErrPrivilegedUser = errors.New("请以当前 Windows 用户的普通权限运行 Tier0")

func RequireUnprivilegedUser() error {
	return requireUnprivilegedToken(windows.GetCurrentProcessToken())
}

func requireUnprivilegedToken(token windows.Token) error {
	var elevated, size uint32
	if err := windows.GetTokenInformation(token, windows.TokenElevation, (*byte)(unsafe.Pointer(&elevated)), uint32(unsafe.Sizeof(elevated)), &size); err != nil {
		return fmt.Errorf("无法检查 Windows 运行权限：%w", err)
	}
	if elevated != 0 {
		return ErrPrivilegedUser
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return fmt.Errorf("无法检查 Windows 运行权限：%w", err)
	}
	for _, group := range groups.AllGroups() {
		if group.Attributes&windows.SE_GROUP_ENABLED != 0 &&
			(group.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || group.Sid.IsWellKnown(windows.WinBuiltinPowerUsersSid)) {
			return ErrPrivilegedUser
		}
	}
	return nil
}

// StartAsDesktopUser 从当前会话的桌面 Shell 取得用户身份，避免 UAC 使用另一管理员账号时写入错误的用户配置。
func StartAsDesktopUser(executable string) error {
	getShellWindow := windows.NewLazySystemDLL("user32.dll").NewProc("GetShellWindow")
	window, _, _ := getShellWindow.Call()
	if window == 0 {
		return errors.New("未找到当前会话的 Windows 桌面")
	}
	var pid, shellSession, currentSession uint32
	if _, err := windows.GetWindowThreadProcessId(windows.HWND(window), &pid); err != nil {
		return err
	}
	if err := windows.ProcessIdToSessionId(pid, &shellSession); err != nil {
		return err
	}
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &currentSession); err != nil {
		return err
	}
	if shellSession != currentSession || shellSession == 0 {
		return errors.New("未找到同一会话的 Windows 桌面用户")
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)

	var shellToken windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &shellToken); err != nil {
		return err
	}
	defer shellToken.Close()
	if err := requireUnprivilegedToken(shellToken); err != nil {
		return err
	}

	var token windows.Token
	if err := windows.DuplicateTokenEx(shellToken, windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE|windows.TOKEN_ASSIGN_PRIMARY,
		nil, windows.SecurityImpersonation, windows.TokenPrimary, &token); err != nil {
		return err
	}
	defer token.Close()

	path, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	commandLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{executable}))
	if err != nil {
		return err
	}
	startup := windows.StartupInfo{Cb: uint32(unsafe.Sizeof(windows.StartupInfo{}))}
	var child windows.ProcessInformation
	createProcess := windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateProcessWithTokenW")
	// Windows 使用目标令牌的用户环境，安装登记也由新进程写入该用户的注册表。
	const logonWithProfile = 1
	ok, _, callErr := createProcess.Call(uintptr(token), logonWithProfile, uintptr(unsafe.Pointer(path)),
		uintptr(unsafe.Pointer(commandLine)), 0, 0, 0, uintptr(unsafe.Pointer(&startup)), uintptr(unsafe.Pointer(&child)))
	if ok == 0 {
		return callErr
	}
	windows.CloseHandle(child.Thread)
	windows.CloseHandle(child.Process)
	return nil
}
