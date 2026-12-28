//go:build linux && !android && (amd64 || arm64)

package odbcdriver

import "github.com/ebitengine/purego"

func loadManager() (*manager, error) {
	// Keep the manager loaded for the process lifetime. Never load a vendor
	// library by path from a Source definition.
	h, err := purego.Dlopen("libodbc.so.2", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, ErrUnavailable
	}
	m, err := bindManager(func(name string) (uintptr, error) { return purego.Dlsym(h, name) })
	if err != nil {
		_ = purego.Dlclose(h)
	}
	return m, err
}
