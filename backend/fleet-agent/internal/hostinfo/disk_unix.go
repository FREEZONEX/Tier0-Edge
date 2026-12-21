//go:build linux || darwin

package hostinfo

import (
	"backend/internal/fleetprotocol"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// CollectDiskSpace accepts only the locally configured Agent data directory.
// It does not sample CPU/memory, traverse files, or execute system utilities.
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
	var stat unix.Statfs_t
	if unix.Statfs(dataDir, &stat) != nil || stat.Bsize <= 0 || stat.Blocks == 0 || stat.Bavail > stat.Blocks {
		return result, failure
	}
	blockSize := uint64(stat.Bsize)
	if stat.Blocks > fleetprotocol.MaxDiskSpaceBytes/blockSize {
		return result, failure
	}
	result.TotalBytes = stat.Blocks * blockSize
	result.AvailableBytes = stat.Bavail * blockSize
	result.CheckedAt = time.Now().UnixMilli()
	return result, nil
}
