package nativedesktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"backend/internal/runtimeenv"
)

const (
	SecretEnv          = "NATIVE_DESKTOP_SECRET"
	ClientID           = "tier0-edge-native"
	ActionPath         = "/native/desktop/action"
	OpenPath           = "/native/desktop/open"
	AccessPasswordPath = "/native/desktop/access-password"
	CallbackPath       = "/native/desktop/callback"
	AuthorizePath      = "/edge-connect/authorize"
	DevicePath         = "/edge-connect/device"
	DeviceStart        = "device-start"
	DeviceStatus       = "device-status"
	DeviceReauthorize  = "device-reauthorize"
	FleetAgentPort     = 19732
)

type Result struct {
	Reason        string      `json:"reason,omitempty"`
	Sync          *SyncStatus `json:"sync,omitempty"`
	WorkspaceName string      `json:"workspaceName,omitempty"`
	NodeID        string      `json:"nodeId,omitempty"`
	NodeName      string      `json:"nodeName,omitempty"`
	WorkspaceURL  string      `json:"workspaceUrl,omitempty"`
	FleetNodeURL  string      `json:"fleetNodeUrl,omitempty"`
	URL           string      `json:"url,omitempty"`
	Connected     bool        `json:"connected"`
	Phase         string      `json:"phase,omitempty"`
	Message       string      `json:"message,omitempty"`
	Configured    bool        `json:"configured,omitempty"`
	Reused        bool        `json:"reused,omitempty"`
}

type SyncStatus struct {
	State             string `json:"state"`
	DefinitionsFailed int64  `json:"definitionsFailed"`
	DeliveriesFailed  int64  `json:"deliveriesFailed"`
	Pending           int64  `json:"pending"`
}

// Request uses the private installation secret and only the loopback listener.
func Request(ctx context.Context, root, action string) (Result, error) {
	var result Result
	settings, err := nativeEnvironment(root)
	if err != nil {
		return result, err
	}
	if settings[SecretEnv] == "" {
		return result, errors.New("native Edge service is not ready")
	}
	network, err := runtimeenv.ReadWindowsNetwork(root)
	if err != nil {
		return result, err
	}
	query := url.Values{"action": {action}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, network.LocalURL()+ActionPath+"?"+query.Encode(), nil)
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+settings[SecretEnv])
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       localRequestTimeout(action),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return result, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return result, fmt.Errorf("desktop request failed (%d): %s", resp.StatusCode, body)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&result)
	return result, err
}

func nativeEnvironment(root string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(root, "state", "environment.json"))
	if err != nil {
		return nil, err
	}
	var settings map[string]string
	err = json.Unmarshal(raw, &settings)
	return settings, err
}

func localRequestTimeout(action string) time.Duration {
	if action == DeviceStart || action == DeviceReauthorize || action == "connect" || action == DeviceStatus || action == "status" || action == "disconnect" && runtime.GOOS == "linux" {
		return 20 * time.Second
	}
	return 4 * time.Second
}
