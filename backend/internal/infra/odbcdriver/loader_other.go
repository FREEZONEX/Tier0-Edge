//go:build (!windows && !linux) || android || (!amd64 && !arm64)

package odbcdriver

func loadManager() (*manager, error) { return nil, ErrUnavailable }
