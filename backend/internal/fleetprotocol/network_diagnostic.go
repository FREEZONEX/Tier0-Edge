package fleetprotocol

const (
	ManagementHostNetworkPath  = "/api/node/v1/fleet/management/host/network"
	ManagementHostNetworkScope = "management.host.network"
)

// HostNetworkRequest 仅允许一个现场设备目标，不提供命令、地址段或报文参数。
type HostNetworkRequest struct {
	Operation string `json:"operation"`
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port,omitempty"`
	PrinterID string `json:"printerId,omitempty"`
}

// NetworkDiagnostic 将探测结果与管理接口的认证、授权错误分开。
type NetworkDiagnostic struct {
	Outcome   string            `json:"outcome"`
	CheckedAt int64             `json:"checkedAt"`
	Addresses []string          `json:"addresses,omitempty"`
	LatencyMs *int64            `json:"latencyMs,omitempty"`
	Printers  *[]NetworkPrinter `json:"printers,omitempty"`
	Printer   *NetworkPrinter   `json:"printer,omitempty"`
}

// NetworkPrinter 只包含近期本地 DNS-SD 广告确认的打印机信息。
type NetworkPrinter struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	URI          string   `json:"uri"`
	State        string   `json:"state,omitempty"`
	StateReasons []string `json:"stateReasons,omitempty"`
}
