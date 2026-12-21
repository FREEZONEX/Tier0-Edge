package k3sruntime

import (
	"context"
	"math"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"backend/internal/fleetprotocol"
)

var nodeNamePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`)

type nodeCapacity struct {
	Metadata struct{ Name string } `json:"metadata"`
	Status   struct {
		Capacity map[string]string `json:"capacity"`
		NodeInfo struct {
			OperatingSystem string `json:"operatingSystem"`
			Architecture    string `json:"architecture"`
		} `json:"nodeInfo"`
	} `json:"status"`
}

// Decode only node-level data; the Summary's cross-namespace Pod statistics
// are neither retained nor forwarded to the Fleet protocol.
type kubeletSummary struct {
	Node struct {
		NodeName string `json:"nodeName"`
		CPU      struct {
			UsageNanoCores *uint64 `json:"usageNanoCores"`
		} `json:"cpu"`
		Memory struct {
			WorkingSetBytes *uint64 `json:"workingSetBytes"`
		} `json:"memory"`
		Fs struct {
			CapacityBytes  *uint64 `json:"capacityBytes"`
			AvailableBytes *uint64 `json:"availableBytes"`
		} `json:"fs"`
	} `json:"node"`
}

func kubeletHostMetrics(ctx context.Context, host fleetprotocol.HostSnapshot) fleetprotocol.HostSnapshot {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	node := host.Hostname
	ip := net.ParseIP(strings.TrimSpace(os.Getenv("TIER0_K3S_NODE_IP")))
	if !nodeNamePattern.MatchString(node) || ip == nil {
		return host
	}
	api, err := newClient()
	if err != nil {
		return host
	}
	defer api.http.CloseIdleConnections()
	var capacity nodeCapacity
	if api.get(ctx, "/api/v1/nodes/"+url.PathEscape(node), nil, &capacity) != nil || capacity.Metadata.Name != node {
		return host
	}
	// Keep the projected CA, rotated token and no-redirect policy. Only the
	// Downward API's host IP and the fixed secure kubelet port are accepted.
	kubelet := *api
	kubelet.origin = url.URL{Scheme: "https", Host: net.JoinHostPort(ip.String(), "10250")}
	var summary kubeletSummary
	if kubelet.get(ctx, "/stats/summary", nil, &summary) != nil {
		return host
	}
	return applyKubeletHostMetrics(host, capacity, summary)
}

func applyKubeletHostMetrics(host fleetprotocol.HostSnapshot, capacity nodeCapacity, summary kubeletSummary) fleetprotocol.HostSnapshot {
	if capacity.Metadata.Name != host.Hostname || summary.Node.NodeName != host.Hostname {
		return host
	}
	host.OS, host.Arch = capacity.Status.NodeInfo.OperatingSystem, capacity.Status.NodeInfo.Architecture
	host.CPU.ErrorCode, host.Memory.ErrorCode = "FLEET_HOST_CPU_UNAVAILABLE", "FLEET_HOST_MEMORY_UNAVAILABLE"
	cpuValue := capacity.Status.Capacity["cpu"]
	cpuScale := uint64(1_000_000_000)
	if strings.HasSuffix(cpuValue, "m") {
		cpuValue, cpuScale = strings.TrimSuffix(cpuValue, "m"), 1_000_000
	}
	cpu, err := strconv.ParseUint(cpuValue, 10, 64)
	if err == nil && cpu > 0 && cpu <= uint64(math.MaxInt32)*1_000_000_000/cpuScale {
		cpu *= cpuScale
		host.LogicalCPU = int((cpu + 999_999_999) / 1_000_000_000)
		if usage := summary.Node.CPU.UsageNanoCores; usage != nil {
			host.CPU = fleetprotocol.CPUUsage{UsagePercent: math.Min(100, float64(*usage)*100/float64(cpu)), Available: true}
		}
	}
	if total, ok := memoryCapacityBytes(capacity.Status.Capacity["memory"]); ok {
		if used := summary.Node.Memory.WorkingSetBytes; used != nil && *used <= total {
			host.Memory = fleetprotocol.MemoryUsage{TotalBytes: total, UsedBytes: *used, Available: true}
		}
	}
	fs := summary.Node.Fs
	if fs.CapacityBytes != nil && fs.AvailableBytes != nil && *fs.CapacityBytes > 0 && *fs.AvailableBytes <= *fs.CapacityBytes {
		// Summary identifies the node filesystem without exposing its mount path.
		host.Disks = []fleetprotocol.DiskUsage{{Name: "nodefs", TotalBytes: *fs.CapacityBytes,
			UsedBytes: *fs.CapacityBytes - *fs.AvailableBytes, Available: true}}
	}
	return host
}

// Node status capacities use canonical integer quantities. Reject unsupported
// or overflowing values instead of guessing a denominator for percentages.
func memoryCapacityBytes(raw string) (uint64, bool) {
	scale := uint64(1)
	for _, unit := range []struct {
		suffix string
		scale  uint64
	}{{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50}, {"Ei", 1 << 60},
		{"k", 1_000}, {"M", 1_000_000}, {"G", 1_000_000_000}, {"T", 1_000_000_000_000}, {"P", 1_000_000_000_000_000}, {"E", 1_000_000_000_000_000_000}} {
		if strings.HasSuffix(raw, unit.suffix) {
			raw, scale = strings.TrimSuffix(raw, unit.suffix), unit.scale
			break
		}
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || value == 0 || value > ^uint64(0)/scale {
		return 0, false
	}
	return value * scale, true
}
