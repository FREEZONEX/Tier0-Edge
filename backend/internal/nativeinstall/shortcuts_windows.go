package nativeinstall

import (
	"backend/internal/runtimeenv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const shortcutName = "Tier0 Edge.lnk"
const shortcutDescription = "Tier0 Edge managed installation shortcut v1"
const shortcutTempPattern = ".tier0-edge-shortcut-*.lnk"

var shortcutShellClass = windows.GUID{Data1: 0x00021401, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
var shortcutShellIID = windows.GUID{Data1: 0x000214f9, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
var shortcutPersistStreamIID = windows.GUID{Data1: 0x00000109, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}

// EnsureShortcuts creates the current user's desktop and Start-menu entries.
// Only the registered Edge installation may create them; isolated upgrade
// workers and Enterprise installations must not take over the user's links.
func EnsureShortcuts(root string) error {
	if !runtimeenv.IsEdge() {
		return nil
	}
	if err := RequireUnprivilegedUser(); err != nil {
		return err
	}
	if err := CheckRootPath(root); err != nil {
		return err
	}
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
		return errors.New("快捷方式的安装登记目录不匹配")
	}
	target := filepath.Join(root, "Tier0.exe")
	if err := SafePath(target); err != nil {
		return err
	}
	if info, err := os.Lstat(target); err != nil || !info.Mode().IsRegular() {
		return errors.New("快捷方式的稳定启动入口不存在")
	}
	return withShortcutCOM(func() error {
		return eachShortcutFolder(func(folder string) error {
			if err := os.MkdirAll(folder, 0700); err != nil {
				return err
			}
			path := filepath.Join(folder, shortcutName)
			if _, err := os.Lstat(path); err == nil {
				_, err = ownedShortcut(path, target, false)
				return err
			} else if !os.IsNotExist(err) {
				return err
			}
			return createShortcut(path, target, root)
		})
	})
}

// RemoveShortcuts is valid after unregistering or removing the executable.
// It never removes a same-name entry belonging to another installation/user.
func RemoveShortcuts(root string) error {
	if !runtimeenv.IsEdge() {
		return nil
	}
	if err := RequireUnprivilegedUser(); err != nil {
		return err
	}
	if err := CheckRootPath(root); err != nil {
		return err
	}
	return withShortcutCOM(func() error {
		return eachShortcutFolder(func(folder string) error {
			target := filepath.Join(root, "Tier0.exe")
			_, err := ownedShortcut(filepath.Join(folder, shortcutName), target, true)
			return err
		})
	})
}

func eachShortcutFolder(action func(string) error) error {
	var result error
	for _, id := range []*windows.KNOWNFOLDERID{windows.FOLDERID_Desktop, windows.FOLDERID_Programs} {
		folder, err := windows.KnownFolderPath(id, windows.KF_FLAG_DEFAULT)
		if err == nil {
			err = action(folder)
		}
		result = errors.Join(result, err)
	}
	return result
}

func withShortcutCOM(action func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	// S_FALSE means this apartment was already initialized; it still requires
	// the matching CoUninitialize. An incompatible apartment is left untouched.
	if err != nil && !errors.Is(err, syscall.Errno(1)) {
		return fmt.Errorf("初始化快捷方式 Shell：%w", err)
	}
	defer windows.CoUninitialize()
	return action()
}

type shortcutCOM struct{ vtable *[21]uintptr }

//go:uintptrescapes
func (object *shortcutCOM) call(method int, arguments ...uintptr) error {
	args := append([]uintptr{uintptr(unsafe.Pointer(object))}, arguments...)
	result, _, _ := syscall.SyscallN(object.vtable[method], args...)
	if int32(result) < 0 {
		return fmt.Errorf("快捷方式 Shell 操作失败：HRESULT 0x%08x", uint32(result))
	}
	return nil
}

func (object *shortcutCOM) release() {
	syscall.SyscallN(object.vtable[2], uintptr(unsafe.Pointer(object)))
}

func (object *shortcutCOM) query(id *windows.GUID) (*shortcutCOM, error) {
	var result *shortcutCOM
	err := object.call(0, uintptr(unsafe.Pointer(id)), uintptr(unsafe.Pointer(&result)))
	return result, err
}

func (object *shortcutCOM) setString(method int, value string) error {
	text, err := windows.UTF16PtrFromString(value)
	if err != nil {
		return err
	}
	err = object.call(method, uintptr(unsafe.Pointer(text)))
	runtime.KeepAlive(text)
	return err
}

func newShortcut() (*shortcutCOM, error) {
	var object *shortcutCOM
	create := windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	result, _, _ := create.Call(uintptr(unsafe.Pointer(&shortcutShellClass)), 0, 1,
		uintptr(unsafe.Pointer(&shortcutShellIID)), uintptr(unsafe.Pointer(&object)))
	if int32(result) < 0 {
		return nil, fmt.Errorf("创建快捷方式 Shell：HRESULT 0x%08x", uint32(result))
	}
	return object, nil
}

func createShortcut(path, target, root string) error {
	link, err := newShortcut()
	if err != nil {
		return err
	}
	defer link.release()
	for _, item := range []struct {
		method int
		value  string
	}{{20, target}, {9, root}, {7, shortcutDescription}} {
		if err := link.setString(item.method, item.value); err != nil {
			return err
		}
	}
	icon, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	if err := link.call(17, uintptr(unsafe.Pointer(icon)), 0); err != nil {
		return err
	}
	runtime.KeepAlive(icon)
	persist, err := link.query(&shortcutPersistStreamIID)
	if err != nil {
		return err
	}
	defer persist.release()
	stream, err := shortcutMemoryStream(nil)
	if err != nil {
		return err
	}
	defer stream.release()
	if err := persist.call(6, uintptr(unsafe.Pointer(stream)), 1); err != nil {
		return err
	}
	if err := stream.call(5, 0, 0, 0); err != nil { // IStream.Seek(0, STREAM_SEEK_SET)
		return err
	}
	data := make([]byte, (1<<20)+1)
	var count uint32
	if err := stream.call(3, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&count))); err != nil {
		return err
	}
	if count == 0 || count > 1<<20 {
		return errors.New("快捷方式内容无效")
	}
	temp, err := os.CreateTemp(filepath.Dir(path), shortcutTempPattern)
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	original, statErr := temp.Stat()
	defer func() {
		_ = temp.Close()
		if !removeReservedShortcutTemp(tempPath, original) {
			_, _ = ownedShortcut(tempPath, target, true)
		}
	}()
	if statErr != nil {
		return statErr
	}
	// Keep the reserved file open while writing. Shell never reopens a mutable
	// pathname for Save, and Windows prevents deleting/replacing this handle.
	if _, err := temp.Write(data[:count]); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if _, err := ownedShortcut(tempPath, target, false); err != nil {
		return err
	}
	from, _ := windows.UTF16PtrFromString(tempPath)
	to, _ := windows.UTF16PtrFromString(path)
	// MoveFile (unlike os.Rename on Windows) refuses to replace an existing link.
	return windows.MoveFile(from, to)
}

func removeReservedShortcutTemp(path string, original os.FileInfo) bool {
	if original == nil {
		return false
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES|windows.DELETE, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	file := os.NewFile(uintptr(handle), path)
	defer file.Close()
	var attributes windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &attributes); err != nil || attributes.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return false
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(original, info) {
		return false
	}
	deleteFile := byte(1)
	return windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1) == nil
}

func shortcutMemoryStream(data []byte) (*shortcutCOM, error) {
	var input uintptr
	if len(data) > 0 {
		input = uintptr(unsafe.Pointer(&data[0]))
	}
	create := windows.NewLazySystemDLL("shlwapi.dll").NewProc("SHCreateMemStream")
	pointer, _, _ := create.Call(input, uintptr(len(data)))
	runtime.KeepAlive(data)
	if pointer == 0 {
		return nil, errors.New("无法创建快捷方式内存流")
	}
	// The unmanaged COM pointer is returned in a Windows ABI register.
	return *(**shortcutCOM)(unsafe.Pointer(&pointer)), nil
}

// Read and delete through the same locked handle. Parsing an in-memory stream
// avoids IPersistFile reopening a path which another process could replace.
func ownedShortcut(path, target string, remove bool) (bool, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false, err
	}
	access := uint32(windows.GENERIC_READ)
	if remove {
		access |= windows.DELETE
	}
	handle, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	file := os.NewFile(uintptr(handle), path)
	defer file.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return false, err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 || info.FileSizeHigh != 0 || info.FileSizeLow > 1<<20 {
		return false, errors.New("快捷方式不是安全的普通文件")
	}
	data, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return false, err
	}
	if len(data) == 0 || len(data) > 1<<20 {
		return false, errors.New("快捷方式内容无效")
	}
	link, err := newShortcut()
	if err != nil {
		return false, err
	}
	defer link.release()
	persist, err := link.query(&shortcutPersistStreamIID)
	if err != nil {
		return false, err
	}
	defer persist.release()
	stream, err := shortcutMemoryStream(data)
	if err != nil {
		return false, err
	}
	defer stream.release()
	if err := persist.call(5, uintptr(unsafe.Pointer(stream))); err != nil {
		return false, err
	}
	var linkTarget, description, arguments [32768]uint16
	// SLGP_RAWPATH: inspect the recorded target; never Resolve a link or search
	// for an executable elsewhere after this installation has been removed.
	if err := link.call(3, uintptr(unsafe.Pointer(&linkTarget[0])), uintptr(len(linkTarget)), 0, 4); err != nil {
		return false, err
	}
	if err := link.call(6, uintptr(unsafe.Pointer(&description[0])), uintptr(len(description))); err != nil {
		return false, err
	}
	if err := link.call(10, uintptr(unsafe.Pointer(&arguments[0])), uintptr(len(arguments))); err != nil {
		return false, err
	}
	if !strings.EqualFold(windows.UTF16ToString(linkTarget[:]), target) || windows.UTF16ToString(description[:]) != shortcutDescription || windows.UTF16ToString(arguments[:]) != "" {
		return false, fmt.Errorf("保留不属于此安装的快捷方式：%s", path)
	}
	if remove {
		deleteFile := byte(1)
		if err := windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1); err != nil {
			return true, err
		}
	}
	return true, nil
}
