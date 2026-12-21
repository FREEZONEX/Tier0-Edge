package k3sruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/internal/fleetprotocol"
)

func TestOptionalHostMetricsUsesExporterCounters(t *testing.T) {
	user, idle := 30, 70
	nodename := "worker-one"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/worker-one/metrics" {
			t.Errorf("unexpected exporter path: %s", r.URL.Path)
		}
		fmt.Fprintf(w, `# TYPE node_uname_info gauge
node_uname_info{nodename="%s",sysname="Linux",machine="x86_64"} 1
# TYPE node_cpu_seconds_total counter
node_cpu_seconds_total{cpu="0",mode="user"} %d
node_cpu_seconds_total{cpu="0",mode="idle"} %d
# TYPE node_memory_MemTotal_bytes gauge
node_memory_MemTotal_bytes 1000
# TYPE node_memory_MemAvailable_bytes gauge
node_memory_MemAvailable_bytes 400
# TYPE node_filesystem_size_bytes gauge
node_filesystem_size_bytes{device="/dev/test",mountpoint="/",fstype="ext4"} 2000
# TYPE node_filesystem_avail_bytes gauge
node_filesystem_avail_bytes{device="/dev/test",mountpoint="/",fstype="ext4"} 700
`, nodename, user, idle)
	}))
	defer server.Close()
	t.Setenv("FLEET_HOST_METRICS_URL", server.URL+"/{node}/metrics")
	t.Setenv("TIER0_K3S_NODE_NAME", "worker-one")
	t.Setenv("TIER0_K3S_KUBELET_METRICS", "true")
	first := HostMetrics(context.Background())
	if first.CPU.Available || first.CPU.ErrorCode != "FLEET_HOST_CPU_WARMING_UP" || !first.Memory.Available || first.Memory.UsedBytes != 600 || len(first.Disks) != 1 || first.Disks[0].UsedBytes != 1300 {
		t.Fatalf("unexpected first scrape: %+v", first)
	}
	user, idle = 50, 90
	second := HostMetrics(context.Background())
	if !second.CPU.Available || second.CPU.UsagePercent != 50 || second.LogicalCPU != 1 {
		t.Fatalf("unexpected CPU delta: %+v", second.CPU)
	}
	user, idle = 1, 1
	if reset := HostMetrics(context.Background()); reset.CPU.Available {
		t.Fatal("counter reset reported available CPU")
	}
	nodename = "different-worker"
	user, idle = 30, 70
	if changed := HostMetrics(context.Background()); changed.CPU.Available || !changed.Memory.Available || changed.CPU.ErrorCode != "FLEET_HOST_CPU_WARMING_UP" {
		t.Fatal("different exporter CPU counters were mixed into the previous sample")
	}
	t.Setenv("FLEET_HOST_METRICS_URL", "")
	t.Setenv("TIER0_K3S_KUBELET_METRICS", "false")
	if missing := HostMetrics(context.Background()); missing.CPU.Available || missing.Memory.Available || len(missing.Disks) != 0 || missing.CPU.ErrorCode != "FLEET_HOST_METRICS_NOT_CONFIGURED" {
		t.Fatal("missing exporter fabricated host metrics")
	}
}

func TestOptionalHostMetricsFailsSoft(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	t.Setenv("FLEET_HOST_METRICS_URL", server.URL)
	host := HostMetrics(context.Background())
	if host.CPU.Available || host.Memory.Available || host.CPU.ErrorCode != "FLEET_HOST_METRICS_UNAVAILABLE" || host.Memory.ErrorCode != "FLEET_HOST_METRICS_UNAVAILABLE" {
		t.Fatalf("failed exporter did not report unavailable: %+v", host)
	}
}

func TestLegacyStreamExecutorCannotBeRestarted(t *testing.T) {
	replicas := 1
	workload := &workload{kind: deployment}
	workload.object.Metadata.Name = "stream-executor"
	workload.object.Spec.Replicas = &replicas
	workload.object.Spec.Template.Spec.Containers = []containerSpec{{Name: "stream-executor", Image: "legacy"}}

	if workload.restartable() {
		t.Fatal("retired stream-executor must not be restartable")
	}
	containers := workload.containers()
	if len(containers) != 1 || containers[0].name != "stream-executor" {
		t.Fatalf("unexpected legacy deployment details: %+v", containers)
	}
	if containers[0].detail.Restartable {
		t.Fatal("legacy stream-executor inventory entry must remain protected")
	}
}

func TestContainerSummariesSkipFullyScaledDownWorkloads(t *testing.T) {
	zero, one := 0, 1
	terminating := time.Now()
	for _, tt := range []struct {
		name      string
		kind      string
		replicas  *int
		pods      []podObject
		wantState string
	}{
		{name: "scaled down Deployment", kind: deployment, replicas: &zero},
		{name: "scaled down StatefulSet", kind: statefulSet, replicas: &zero},
		{name: "Pod has not terminated", kind: deployment, replicas: &zero, pods: []podObject{{Metadata: objectMetadata{DeletionTimestamp: &terminating}}}, wantState: "stopped"},
		{name: "desired Pod is missing", kind: statefulSet, replicas: &one, wantState: "starting"},
		{name: "default replica still desired", kind: deployment, wantState: "starting"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := &workload{kind: tt.kind, pods: tt.pods}
			w.object.Metadata.Name = "service"
			w.object.Spec.Replicas = tt.replicas
			w.object.Spec.Template.Spec.Containers = []containerSpec{{Name: "service"}}
			items := containerSummaries([]*workload{w})
			if tt.wantState == "" {
				if len(items) != 0 {
					t.Fatalf("expected a fully scaled-down workload to be hidden, got %+v", items)
				}
				return
			}
			if len(items) != 1 || items[0].State != tt.wantState {
				t.Fatalf("expected a listed workload in state %q, got %+v", tt.wantState, items)
			}
		})
	}
}

func TestKubeletHostMetricsUsesNodeCapacityAndSummary(t *testing.T) {
	var capacity nodeCapacity
	var summary kubeletSummary
	if err := json.Unmarshal([]byte(`{"metadata":{"name":"worker-one"},"status":{"capacity":{"cpu":"8","memory":"16375636Ki"},"nodeInfo":{"operatingSystem":"linux","architecture":"amd64"}}}`), &capacity); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"node":{"nodeName":"worker-one","cpu":{"usageNanoCores":2000000000},"memory":{"workingSetBytes":4294967296},"fs":{"capacityBytes":1000,"availableBytes":250}},"pods":[{"podRef":{"namespace":"other-namespace"}}]}`), &summary); err != nil {
		t.Fatal(err)
	}
	initial := fleetprotocol.HostSnapshot{Hostname: "worker-one"}
	host := applyKubeletHostMetrics(initial, capacity, summary)
	if !host.CPU.Available || host.CPU.UsagePercent != 25 || host.LogicalCPU != 8 || host.OS != "linux" || host.Arch != "amd64" {
		t.Fatalf("unexpected node CPU/identity: %+v", host)
	}
	if !host.Memory.Available || host.Memory.TotalBytes != 16375636*1024 || host.Memory.UsedBytes != 4294967296 || len(host.Disks) != 1 || host.Disks[0].UsedBytes != 750 {
		t.Fatalf("unexpected node memory/filesystem: %+v", host)
	}
	capacity.Status.Capacity["cpu"] = "8000m"
	if milli := applyKubeletHostMetrics(initial, capacity, summary); !milli.CPU.Available || milli.CPU.UsagePercent != 25 {
		t.Fatal("millicore node capacity was not normalized")
	}
	summary.Node.NodeName = "other-worker"
	if wrong := applyKubeletHostMetrics(initial, capacity, summary); wrong.CPU.Available || wrong.Memory.Available || len(wrong.Disks) != 0 {
		t.Fatal("another node's Summary was accepted")
	}
	summary.Node.NodeName = "worker-one"
	capacity.Metadata.Name = "other-worker"
	if wrong := applyKubeletHostMetrics(initial, capacity, summary); wrong.CPU.Available || wrong.Memory.Available || len(wrong.Disks) != 0 {
		t.Fatal("another node's capacity was accepted")
	}
	capacity.Metadata.Name = "worker-one"
	capacity.Status.Capacity["cpu"], capacity.Status.Capacity["memory"] = "0", "18446744073709551615Ki"
	available := uint64(1001)
	summary.Node.Fs.AvailableBytes = &available
	if invalid := applyKubeletHostMetrics(initial, capacity, summary); invalid.CPU.Available || invalid.Memory.Available || len(invalid.Disks) != 0 {
		t.Fatal("invalid or overflowing resource quantities were reported available")
	}
	capacity.Status.Capacity["cpu"], capacity.Status.Capacity["memory"] = "8", "16375636Ki"
	summary.Node.CPU.UsageNanoCores, summary.Node.Memory.WorkingSetBytes = nil, nil
	if missing := applyKubeletHostMetrics(initial, capacity, summary); missing.CPU.Available || missing.Memory.Available {
		t.Fatal("missing Summary fields became zero usage")
	}
	idle := uint64(0)
	summary.Node.CPU.UsageNanoCores = &idle
	if zero := applyKubeletHostMetrics(initial, capacity, summary); !zero.CPU.Available || zero.CPU.UsagePercent != 0 {
		t.Fatal("valid idle CPU was reported unavailable")
	}
}
