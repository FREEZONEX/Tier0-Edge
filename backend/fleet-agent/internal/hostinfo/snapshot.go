package hostinfo

import (
	"os"
	"runtime"

	"backend/internal/fleetprotocol"
	"backend/internal/runtimeenv"
)

type Snapshot = fleetprotocol.HostSnapshot

func Collect() Snapshot {
	if runtimeenv.IsK3s() {
		return Snapshot{
			OS: runtime.GOOS, Arch: runtime.GOARCH,
			CPU:    fleetprotocol.CPUUsage{ErrorCode: "FLEET_HOST_CPU_UNAVAILABLE"},
			Memory: fleetprotocol.MemoryUsage{ErrorCode: "FLEET_HOST_MEMORY_UNAVAILABLE"},
		}
	}
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "unknown"
	}
	cpu, memory, disks := collectResourceUsage()

	return Snapshot{
		Hostname:   hostname,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		LogicalCPU: runtime.NumCPU(),
		CPU:        cpu,
		Memory:     memory,
		Disks:      disks,
	}
}
