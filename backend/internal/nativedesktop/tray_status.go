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
	"time"

	"backend/internal/fleetprotocol"
	"backend/internal/runtimeenv"
)

// RequestTrayStatus prefers Backend's authorization state when available.
// Fleet Agent can still report an existing connection while Backend is down.
func RequestTrayStatus(ctx context.Context, root, program string, backendReady bool) (Result, error) {
	if backendReady {
		result, err := Request(ctx, root, "status")
		if err == nil && result.Reason != "status_unavailable" {
			return result, nil
		}
	}
	return requestFleetStatus(ctx, root, program)
}

func requestFleetStatus(ctx context.Context, root, program string) (Result, error) {
	settings, err := nativeEnvironment(root)
	if err != nil {
		return Result{}, err
	}
	token := settings["FLEET_AGENT_LOCAL_TOKEN"]
	if token == "" {
		return Result{}, errors.New("local Fleet Agent is not configured")
	}
	var ports struct{ Offset int }
	if raw, err := os.ReadFile(filepath.Join(root, "state", "ports.json")); err == nil {
		if err := json.Unmarshal(raw, &ports); err != nil {
			return Result{}, err
		}
	} else if !os.IsNotExist(err) {
		return Result{}, err
	}
	if ports.Offset < 0 || ports.Offset > runtimeenv.MaxNativePortOffset {
		return Result{}, errors.New("invalid native port offset")
	}
	address := fmt.Sprintf("http://127.0.0.1:%d/v1/status", FleetAgentPort+ports.Offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("Fleet Agent status request failed (%d)", resp.StatusCode)
	}
	var status fleetprotocol.AgentStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&status); err != nil {
		return Result{}, err
	}
	if !status.Configured {
		return Result{Phase: "unconfigured"}, nil
	}
	site, err := PackageSiteProfile(program)
	if err != nil {
		return Result{}, err
	}
	profile, _ := LookupSiteProfile(site)
	if !profile.MatchesCenter(status.CenterURL) {
		return Result{}, errors.New("Fleet Agent is connected to a different cloud site")
	}
	result := Result{Configured: true, Phase: "reconnecting", NodeID: status.FleetNodeID}
	if status.ConnectionState == fleetprotocol.ConnectionConnected {
		result.Phase = "connected"
		result.Connected = true
	}
	applyFleetDisplay(root, site, profile, &result)
	return result, nil
}

func applyFleetDisplay(root, site string, profile SiteProfile, result *Result) {
	paths, err := fleetPathsForSite(root, site, false)
	if err != nil || result.NodeID == "" {
		return
	}
	raw, err := os.ReadFile(filepath.Join(paths.Identity, "connection-switch.json"))
	if err != nil {
		return
	}
	var binding struct {
		CenterURL        string
		NodeID           string
		State            string
		DesktopWorkspace struct {
			ID, Name, NodeName string
		}
	}
	if json.Unmarshal(raw, &binding) != nil || binding.State == "cancelled" ||
		binding.NodeID != result.NodeID || !profile.MatchesCenter(binding.CenterURL) {
		return
	}
	workspace := binding.DesktopWorkspace
	if workspace.ID == "" {
		return
	}
	result.NodeName = workspace.NodeName
	result.WorkspaceName = workspace.Name
	if result.WorkspaceName == "" {
		result.WorkspaceName = workspace.ID
	}
	path := profile.CloudOrigin + "/ws/" + url.PathEscape(workspace.ID) + "/streams"
	query := url.Values{"tab": {"fleet"}, "fleetNode": {result.NodeID}}
	result.FleetNodeURL = path + "?" + query.Encode()
}
