package k3sruntime

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/fleetprotocol"
	"github.com/google/uuid"
)

const maxLogBytes = 128 << 10

var (
	logSecret   = regexp.MustCompile(`(?i)(["']?(?:password|token|secret|api[_-]?key)["']?\s*[:=]\s*["']?)[^\s"',;]+`)
	logBearer   = regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9._~+/=-]+`)
	logUserInfo = regexp.MustCompile(`(://)[^\s/@]+:[^\s/@]+@`)
)

type Provider struct {
	client     *client
	configErr  error
	mu         sync.Mutex
	operations map[string]fleetprotocol.RuntimeOperation
}

var _ fleetprotocol.RuntimeProvider = (*Provider)(nil)

func New() *Provider {
	client, err := newClient()
	return &Provider{client: client, configErr: err, operations: make(map[string]fleetprotocol.RuntimeOperation)}
}

func (p *Provider) Configured() bool { return p.configErr == nil }

func (p *Provider) inventory(ctx context.Context) ([]*workload, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	return p.client.workloads(ctx)
}

func (p *Provider) find(ctx context.Context, id string) (serviceContainer, error) {
	workloads, err := p.inventory(ctx)
	if err != nil {
		return serviceContainer{}, err
	}
	for _, workload := range workloads {
		for _, item := range workload.containers() {
			if item.detail.ContainerID == id {
				return item, nil
			}
		}
	}
	return serviceContainer{}, ErrNotFound
}

func (p *Provider) Containers(ctx context.Context) (fleetprotocol.ContainerSnapshot, error) {
	workloads, err := p.inventory(ctx)
	if err != nil {
		return fleetprotocol.ContainerSnapshot{}, err
	}
	snapshot := fleetprotocol.ContainerSnapshot{
		RuntimeMode: "k3s", InstallationID: p.client.installation,
		SnapshotID: uuid.NewString(), ObservedAt: time.Now().UnixMilli(),
		Containers: containerSummaries(workloads), Errors: []fleetprotocol.CollectionError{},
	}
	versionCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var version struct {
		GitVersion string `json:"gitVersion"`
		Platform   string `json:"platform"`
	}
	if err := p.client.get(versionCtx, "/version", nil, &version); err == nil && strings.TrimSpace(version.GitVersion) != "" {
		snapshot.Engine.Version = strings.TrimSpace(version.GitVersion)
		snapshot.Engine.OS, snapshot.Engine.Arch, _ = strings.Cut(version.Platform, "/")
	} else {
		// Version discovery must not hide an otherwise valid workload inventory.
		snapshot.Errors = append(snapshot.Errors, fleetprotocol.CollectionError{Code: "RUNTIME_KUBERNETES_VERSION_UNAVAILABLE"})
	}
	snapshot.Summary = fleetprotocol.SummarizeContainers(snapshot.Containers)
	return snapshot, nil
}

func containerSummaries(workloads []*workload) []fleetprotocol.Summary {
	containers := []fleetprotocol.Summary{}
	for _, workload := range workloads {
		// A workload with no desired or remaining instances is no longer
		// part of the active runtime.
		if workload.replicas() == 0 && len(workload.pods) == 0 {
			continue
		}
		for _, item := range workload.containers() {
			containers = append(containers, item.detail.Summary)
		}
	}
	slices.SortFunc(containers, func(a, b fleetprotocol.Summary) int {
		return strings.Compare(a.ContainerID, b.ContainerID)
	})
	return containers
}

func (p *Provider) Container(ctx context.Context, id string) (fleetprotocol.Detail, error) {
	item, err := p.find(ctx, id)
	return item.detail, err
}

func (p *Provider) List(ctx context.Context) (fleetprotocol.RuntimeSnapshot, error) {
	containers, err := p.Containers(ctx)
	if err != nil {
		return fleetprotocol.RuntimeSnapshot{}, err
	}
	snapshot := fleetprotocol.RuntimeSnapshot{
		RuntimeMode: containers.RuntimeMode, ObservedAt: containers.ObservedAt,
		Items: make([]fleetprotocol.RuntimeItem, 0, len(containers.Containers)),
	}
	for _, container := range containers.Containers {
		item := fleetprotocol.RuntimeItem{
			InstallationID: containers.InstallationID, ID: container.ContainerID, Name: container.DisplayName,
			State: container.State, Health: container.HealthStatus, Version: container.Image,
			StartedAt: container.StartedAt, RestartCount: container.RestartCount,
			Actions: []string{}, Dependencies: []string{},
		}
		if container.Restartable {
			item.Actions = append(item.Actions, "restart")
		} else {
			item.Protection = "RUNTIME_ACTION_UNAVAILABLE"
		}
		snapshot.Items = append(snapshot.Items, item)
	}
	return snapshot, nil
}

func (p *Provider) Logs(ctx context.Context, req fleetprotocol.RuntimeRequest) (fleetprotocol.RuntimeLogs, error) {
	if req.Tail < 0 || req.Tail > 2000 || req.LimitBytes < 0 || req.Since < 0 {
		return fleetprotocol.RuntimeLogs{}, fleetprotocol.ErrRuntimeRequest
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	item, err := p.find(ctx, req.ResourceID)
	if err != nil {
		return fleetprotocol.RuntimeLogs{}, err
	}
	if item.pod == nil {
		return fleetprotocol.RuntimeLogs{}, ErrLogsUnavailable
	}
	if req.Tail == 0 {
		req.Tail = 500
	}
	timestamps := req.Timestamps == nil || *req.Timestamps
	query := url.Values{
		"container": {item.name}, "tailLines": {strconv.Itoa(req.Tail)}, "timestamps": {strconv.FormatBool(timestamps)},
	}
	if req.Since > 0 {
		now := time.Now().UTC()
		since := time.UnixMilli(req.Since)
		if since.After(now) || since.Before(now.Add(-24*time.Hour)) {
			return fleetprotocol.RuntimeLogs{}, fleetprotocol.ErrRuntimeRequest
		}
		query.Set("sinceTime", since.UTC().Format(time.RFC3339Nano))
	}
	limit := maxLogBytes
	if req.LimitBytes > 0 {
		limit = min(limit, req.LimitBytes)
	}
	path := p.client.corePath("pods/" + item.pod.Metadata.Name)
	response, err := p.client.request(ctx, http.MethodGet, path+"/log", query, nil)
	if err != nil {
		return fleetprotocol.RuntimeLogs{}, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	response.Body.Close()
	if readErr != nil {
		return fleetprotocol.RuntimeLogs{}, ErrLogsUnavailable
	}
	// StatefulSet Pod names are reused. Check its UID again before returning
	// logs obtained using a name that might have changed owners.
	var current podObject
	if err = p.client.get(ctx, path, nil, &current); err != nil {
		return fleetprotocol.RuntimeLogs{}, err
	}
	if !p.client.owned(current.Metadata) || current.Metadata.UID != item.pod.Metadata.UID ||
		controller(current.Metadata) != controller(item.pod.Metadata) {
		return fleetprotocol.RuntimeLogs{}, ErrNotFound
	}

	truncated := len(raw) > limit
	if truncated {
		if lineEnd := bytes.LastIndexByte(raw[:limit], '\n'); lineEnd >= 0 {
			raw = raw[:lineEnd+1]
		} else {
			raw = nil
		}
	}
	text := redactLogs(string(raw))
	if len(text) > maxLogBytes {
		text = text[:maxLogBytes]
		truncated = true
	}
	return fleetprotocol.RuntimeLogs{ResourceID: req.ResourceID, Text: text, Truncated: truncated}, nil
}

func redactLogs(text string) string {
	for _, entry := range os.Environ() {
		key, value, _ := strings.Cut(entry, "=")
		if len(value) >= 8 && (strings.Contains(key, "PASSWORD") || strings.Contains(key, "SECRET") ||
			strings.Contains(key, "TOKEN") || strings.HasSuffix(key, "_KEY") || strings.HasSuffix(key, "_DB_URL")) {
			text = strings.ReplaceAll(text, value, "[redacted]")
		}
	}
	text = logSecret.ReplaceAllString(text, "${1}[redacted]")
	text = logBearer.ReplaceAllString(text, "${1}[redacted]")
	return logUserInfo.ReplaceAllString(text, "${1}[redacted]@")
}
