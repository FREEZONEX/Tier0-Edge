//go:build !linux && !windows && !darwin

package hostinfo

import (
	"backend/internal/fleetprotocol"
	"errors"
)

func CollectDiskSpace(string) (fleetprotocol.HostDiskSpace, error) {
	return fleetprotocol.HostDiskSpace{}, errors.New("FLEET_HOST_DISK_UNAVAILABLE")
}
