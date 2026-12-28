//go:build windows && (amd64 || arm64)

package odbcdriver

import "golang.org/x/sys/windows"

func loadManager() (*manager, error) {
	h, err := windows.LoadLibraryEx("odbc32.dll", 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return nil, ErrUnavailable
	}
	m, err := bindManager(func(name string) (uintptr, error) { return windows.GetProcAddress(h, name) })
	if err != nil {
		_ = windows.FreeLibrary(h)
	}
	return m, err
}
