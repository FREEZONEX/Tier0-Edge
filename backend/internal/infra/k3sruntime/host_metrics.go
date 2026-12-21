package k3sruntime

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"backend/internal/fleetprotocol"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
)

type cpuCounters struct {
	total, idle float64
	at          time.Time
	endpoint    string
	node        string
	series      string
}

var hostCPUHistory struct {
	sync.Mutex
	previous cpuCounters
}

// HostMetrics prefers an explicit node-exporter endpoint. The optional kubelet
// adapter reads node-level Summary statistics, never this container's usage.
func HostMetrics(ctx context.Context) fleetprotocol.HostSnapshot {
	node := strings.TrimSpace(os.Getenv("TIER0_K3S_NODE_NAME"))
	host := fleetprotocol.HostSnapshot{
		Hostname: node,
		OS:       runtime.GOOS, Arch: runtime.GOARCH,
		CPU:    fleetprotocol.CPUUsage{ErrorCode: "FLEET_HOST_METRICS_UNAVAILABLE"},
		Memory: fleetprotocol.MemoryUsage{ErrorCode: "FLEET_HOST_METRICS_UNAVAILABLE"},
	}
	endpoint := strings.TrimSpace(os.Getenv("FLEET_HOST_METRICS_URL"))
	if endpoint == "" {
		if strings.EqualFold(strings.TrimSpace(os.Getenv("TIER0_K3S_KUBELET_METRICS")), "true") {
			return kubeletHostMetrics(ctx, host)
		}
		host.CPU.ErrorCode, host.Memory.ErrorCode = "FLEET_HOST_METRICS_NOT_CONFIGURED", "FLEET_HOST_METRICS_NOT_CONFIGURED"
		return host
	}
	if strings.Contains(endpoint, "{node}") && node == "" {
		return host
	}
	endpoint = strings.ReplaceAll(endpoint, "{node}", url.PathEscape(node))
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return host
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return host
	}
	req.Header.Set("Accept", "text/plain; version=0.0.4")
	client := &http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return host
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return host
	}
	const maxBody = 8 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil || len(data) > maxBody {
		return host
	}
	var parser expfmt.TextParser
	metrics, err := parser.TextToMetricFamilies(bytes.NewReader(data))
	if err != nil {
		return host
	}
	host.CPU.ErrorCode, host.Memory.ErrorCode = "FLEET_HOST_CPU_UNAVAILABLE", "FLEET_HOST_MEMORY_UNAVAILABLE"
	applyHostMetrics(&host, metrics, endpoint, time.Now())
	return host
}

func metricLabels(metric *dto.Metric) map[string]string {
	labels := make(map[string]string)
	for _, label := range metric.Label {
		labels[label.GetName()] = label.GetValue()
	}
	return labels
}

func gaugeValue(family *dto.MetricFamily) (float64, bool) {
	if family == nil || len(family.Metric) != 1 || family.Metric[0].Gauge == nil {
		return 0, false
	}
	v := family.Metric[0].Gauge.GetValue()
	return v, !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v < math.Exp2(64)
}

func applyHostMetrics(host *fleetprotocol.HostSnapshot, metrics map[string]*dto.MetricFamily, endpoint string, now time.Time) {
	if family := metrics["node_uname_info"]; family != nil && len(family.Metric) == 1 {
		labels := metricLabels(family.Metric[0])
		if host.Hostname == "" {
			host.Hostname = labels["nodename"]
		}
		host.OS, host.Arch = strings.ToLower(labels["sysname"]), labels["machine"]
	}
	total, hasTotal := gaugeValue(metrics["node_memory_MemTotal_bytes"])
	available, hasAvailable := gaugeValue(metrics["node_memory_MemAvailable_bytes"])
	if hasTotal && hasAvailable && total > 0 && available <= total {
		host.Memory = fleetprotocol.MemoryUsage{TotalBytes: uint64(total), UsedBytes: uint64(total - available), Available: true}
	}
	current := cpuCounters{endpoint: endpoint, at: now}
	if family := metrics["node_uname_info"]; family != nil && len(family.Metric) == 1 {
		current.node = metricLabels(family.Metric[0])["nodename"]
	}
	cpus := make(map[string]bool)
	idleCPUs := make(map[string]bool)
	var series []string
	validCPU := true
	if family := metrics["node_cpu_seconds_total"]; family != nil {
		for _, metric := range family.Metric {
			labels := metricLabels(metric)
			if metric.Counter == nil || labels["cpu"] == "" || labels["mode"] == "" || labels["mode"] == "guest" || labels["mode"] == "guest_nice" {
				continue
			}
			value := metric.Counter.GetValue()
			if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				validCPU = false
				continue
			}
			series = append(series, labels["cpu"]+":"+labels["mode"])
			cpus[labels["cpu"]] = true
			current.total += value
			if labels["mode"] == "idle" {
				current.idle += value
				idleCPUs[labels["cpu"]] = true
			}
		}
	}
	host.LogicalCPU = len(cpus)
	sort.Strings(series)
	current.series = strings.Join(series, ",")
	if validCPU && len(cpus) > 0 && len(idleCPUs) == len(cpus) && current.total > 0 {
		host.CPU.ErrorCode = "FLEET_HOST_CPU_WARMING_UP"
		hostCPUHistory.Lock()
		previous := hostCPUHistory.previous
		if previous.endpoint == endpoint && previous.node == current.node && previous.series == current.series && !now.Before(previous.at) && now.Sub(previous.at) <= 5*time.Minute {
			totalDelta, idleDelta := current.total-previous.total, current.idle-previous.idle
			if totalDelta > 0 && idleDelta >= 0 && idleDelta <= totalDelta {
				host.CPU = fleetprotocol.CPUUsage{UsagePercent: 100 * (1 - idleDelta/totalDelta), Available: true}
			}
		}
		if !now.Before(previous.at) {
			hostCPUHistory.previous = current
		}
		hostCPUHistory.Unlock()
	}
	free := make(map[string]float64)
	if family := metrics["node_filesystem_avail_bytes"]; family != nil {
		for _, metric := range family.Metric {
			labels := metricLabels(metric)
			if value, ok := gaugeValue(&dto.MetricFamily{Metric: []*dto.Metric{metric}}); ok {
				free[filesystemKey(labels)] = value
			}
		}
	}
	if family := metrics["node_filesystem_size_bytes"]; family != nil {
		for _, metric := range family.Metric {
			labels := metricLabels(metric)
			switch labels["fstype"] {
			case "", "tmpfs", "devtmpfs", "overlay", "squashfs", "proc", "sysfs", "cgroup", "cgroup2", "nsfs", "tracefs", "debugfs", "ramfs":
				continue
			}
			total, ok := gaugeValue(&dto.MetricFamily{Metric: []*dto.Metric{metric}})
			available, hasFree := free[filesystemKey(labels)]
			if !ok || !hasFree || total <= 0 || available > total || labels["device"] == "" || labels["mountpoint"] == "" {
				continue
			}
			host.Disks = append(host.Disks, fleetprotocol.DiskUsage{Name: labels["device"], MountPoint: labels["mountpoint"], TotalBytes: uint64(total), UsedBytes: uint64(total - available), Available: true})
		}
	}
	sort.Slice(host.Disks, func(i, j int) bool { return host.Disks[i].MountPoint < host.Disks[j].MountPoint })
}

func filesystemKey(labels map[string]string) string {
	return labels["device"] + "\x00" + labels["mountpoint"] + "\x00" + labels["fstype"]
}
