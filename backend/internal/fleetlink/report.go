package fleetlink

import (
	"encoding/json"
	"time"
	"unicode/utf8"
)

const ReportFreshness = time.Minute

type Heartbeat struct {
	AgentVersion    string `json:"agentVersion"`
	ProtocolVersion string `json:"protocolVersion"`
	OS              string `json:"os"`
	Arch            string `json:"arch"`
}

type RuntimeSummary struct {
	Historical int `json:"historical"`
	Total      int `json:"total"`
	Running    int `json:"running"`
	Unhealthy  int `json:"unhealthy"`
}

// Status contains replaceable observations only. No hostnames, mount paths,
// credentials, business acknowledgements or commands enter the report topic.
type Status struct {
	Heartbeat
	CPU        *float64        `json:"cpuPercent,omitempty"`
	TotalBytes uint64          `json:"memoryTotalBytes,omitempty"`
	UsedBytes  uint64          `json:"memoryUsedBytes,omitempty"`
	DiskPeak   *float64        `json:"diskPeakPercent,omitempty"`
	Runtime    *RuntimeSummary `json:"runtime,omitempty"`
	Data       string          `json:"dataTransport,omitempty"`
	ObservedAt int64           `json:"observedAt"`
}

func DecodeStatus(raw []byte, now time.Time) (Status, error) {
	var v Status
	if len(raw) > 64<<10 || json.Unmarshal(raw, &v) != nil || v.AgentVersion == "" || v.ProtocolVersion == "" ||
		utf8.RuneCountInString(v.AgentVersion) > 64 || utf8.RuneCountInString(v.ProtocolVersion) > 32 ||
		utf8.RuneCountInString(v.OS) > 32 || utf8.RuneCountInString(v.Arch) > 32 ||
		v.UsedBytes > v.TotalBytes || v.CPU != nil && (*v.CPU < 0 || *v.CPU > 100) ||
		v.DiskPeak != nil && (*v.DiskPeak < 0 || *v.DiskPeak > 100) ||
		v.Data != "" && !Providers().Supports(v.Data, DataChannel) ||
		v.ObservedAt < now.Add(-ReportFreshness).UnixMilli() || v.ObservedAt > now.Add(30*time.Second).UnixMilli() {
		return Status{}, ErrInvalid
	}
	if r := v.Runtime; r != nil && (r.Total < 0 || r.Running < 0 || r.Unhealthy < 0 || r.Historical < 0 || r.Running > r.Total || r.Unhealthy > r.Total) {
		return Status{}, ErrInvalid
	}
	return v, nil
}
