package hostinfo

import (
	"backend/internal/fleetprotocol"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// The caller-available value respects quotas and excludes space unavailable to
// this installation's user. The request never supplies a volume or path.
func CollectDiskSpace(dataDir string) (fleetprotocol.HostDiskSpace, error) {
	var result fleetprotocol.HostDiskSpace
	failure := errors.New("FLEET_HOST_DISK_UNAVAILABLE")
	if !filepath.IsAbs(dataDir) {
		return result, failure
	}
	info, err := os.Stat(dataDir)
	if err != nil || !info.IsDir() {
		return result, failure
	}
	path, err := windows.UTF16PtrFromString(dataDir)
	if err != nil {
		return result, failure
	}
	var available, total uint64
	if windows.GetDiskFreeSpaceEx(path, &available, &total, nil) != nil || total == 0 || available > total || total > fleetprotocol.MaxDiskSpaceBytes {
		return result, failure
	}
	result.TotalBytes = total
	result.AvailableBytes = available
	result.CheckedAt = time.Now().UnixMilli()
	return result, nil
}
