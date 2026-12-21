package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/cluster"
	"backend/internal/nativedesktop"
	"backend/internal/repo"

	"github.com/zeromicro/go-zero/core/logx"
)

var (
	deviceIDPattern             = regexp.MustCompile("^[A-Za-z0-9_-]{22}$")
	deviceSecretPattern         = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")
	errDeviceServiceUnavailable = errors.New("cloud authorization service unavailable")
)

const (
	deviceConnectTimeout        = 3 * time.Minute
	deviceReadinessPollInterval = 1200 * time.Millisecond
)

type deviceGrant struct {
	cluster.OnboardConnectionRequest
	ClaimID string `json:"claimId"`
}

type deviceReply struct {
	FailureReason   string       `json:"failureReason"`
	ID              string       `json:"id"`
	DeviceCode      string       `json:"deviceCode"`
	VerificationURL string       `json:"verificationUrl"`
	ExpiresIn       int          `json:"expiresIn"`
	Interval        int          `json:"interval"`
	IntervalMs      int          `json:"intervalMs"`
	State           string       `json:"state"`
	Error           string       `json:"error"`
	Grant           *deviceGrant `json:"grant"`
}

type nativeDevice struct {
	id, code string
	cancel   context.CancelFunc
	result   nativedesktop.Result // protected by nativeDesktop.mu
}

func (d *nativeDesktop) startDevice(ctx context.Context, reauthorize bool) nativedesktop.Result {
	d.fleetMu.Lock()
	defer d.fleetMu.Unlock()
	current := d.fleetDeviceStatus(ctx, "")
	reset := reauthorize && current.Phase == "reauthorize"
	switch {
	case reset:
		if _, err := d.ctx.App.Cluster.DisconnectCurrentConnection(ctx); err != nil {
			current.Message = "Could not reset the expired authorization. Try again or check the service logs."
			return current
		}
	case current.Phase != "unconfigured":
		return current
	}

	d.mu.Lock()
	if d.device != nil {
		result := d.device.result
		if !reset && !result.Configured && (result.Phase == "waiting" || result.Phase == "connecting") {
			result.Reused = true
			d.mu.Unlock()
			return result
		}
		d.device.cancel()
	}
	d.device = nil
	d.mu.Unlock()

	connected, err := d.ctx.App.Cluster.NativeDesktopConnected(ctx)
	if err != nil {
		return deviceFailure("Local Fleet Agent is unavailable. Check service logs and restart services.")
	}
	if connected {
		return nativedesktop.Result{Configured: true, Phase: "reconnecting"}
	}
	if cluster.ValidateOnboardOrigin(d.site.CloudOrigin) != nil {
		return deviceFailure("The cloud site for this package is unavailable.")
	}
	claimID, err := d.ctx.App.Cluster.NativeDesktopClaimID(ctx)
	if err != nil {
		return deviceFailure("Could not read the Edge installation identity.")
	}
	form := url.Values{"action": {"create"}, "claimId": {claimID}}
	d.addDeviceDetails(ctx, form)
	reply, err := d.deviceRequest(ctx, form)
	if errors.Is(err, errDeviceServiceUnavailable) || reply.Error == "temporarily_unavailable" {
		return deviceFailure("Tier0 Cloud authorization is temporarily unavailable. Try again later.")
	}
	if reply.Error == "slow_down" {
		return deviceFailure("A cloud authorization was just started. Wait a few seconds and try again.")
	}
	if err != nil || reply.Error != "" {
		return deviceFailure("Could not start cloud authorization. Check this device's Internet access and try again.")
	}
	link, err := url.Parse(reply.VerificationURL)
	if err != nil || link.Scheme+"://"+link.Host != d.site.CloudOrigin || link.Path != nativedesktop.AuthorizePath ||
		link.User != nil || link.Fragment != "" || link.RawQuery != (url.Values{"device": {reply.ID}}).Encode() ||
		!deviceIDPattern.MatchString(reply.ID) || !deviceSecretPattern.MatchString(reply.DeviceCode) ||
		reply.ExpiresIn < 30 || reply.ExpiresIn > 900 || reply.Interval < 5 || reply.Interval > 30 {
		return deviceFailure("The cloud site returned an invalid authorization session.")
	}
	worker, cancel := context.WithCancel(context.Background())
	device := &nativeDevice{
		id: reply.ID, code: reply.DeviceCode, cancel: cancel,
		result: nativedesktop.Result{Phase: "waiting", URL: link.String()},
	}
	d.mu.Lock()
	d.device = device
	result := device.result
	d.mu.Unlock()
	interval := time.Duration(reply.Interval) * time.Second
	if reply.IntervalMs >= 1000 && reply.IntervalMs <= 30000 {
		interval = time.Duration(reply.IntervalMs) * time.Millisecond
	}
	go d.waitForDevice(worker, device, time.Duration(reply.ExpiresIn)*time.Second, interval)
	return result
}

func (d *nativeDesktop) addDeviceDetails(ctx context.Context, fields url.Values) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	hostname, _ := os.Hostname()
	fields.Set("deviceName", hostname)
	fields.Set("os", runtime.GOOS)
	fields.Set("arch", runtime.GOARCH)
	fields.Set("logicalCpu", strconv.Itoa(runtime.NumCPU()))
	host, err := d.ctx.App.Cluster.CurrentHost(ctx)
	if err != nil || host == nil {
		return
	}
	fields.Set("deviceName", host.Hostname)
	fields.Set("os", host.OS)
	fields.Set("arch", host.Arch)
	fields.Set("logicalCpu", strconv.Itoa(host.LogicalCPU))
	if host.Memory.Available {
		fields.Set("memoryBytes", strconv.FormatUint(host.Memory.TotalBytes, 10))
	}
}

func (d *nativeDesktop) deviceStatus(ctx context.Context) nativedesktop.Result {
	current := d.fleetDeviceStatus(ctx, "")
	if current.Phase != "unconfigured" {
		return current
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.device != nil && !d.device.result.Configured {
		switch d.device.result.Phase {
		case "waiting", "connecting", "failed":
			return d.device.result
		}
	}
	return current
}

func (d *nativeDesktop) fleetDeviceStatus(ctx context.Context, expectedNode string) nativedesktop.Result {
	raw, err := d.ctx.App.Cluster.CollaborationCurrent(ctx)
	state, ok := raw.(map[string]any)
	if err != nil || !ok {
		return nativedesktop.Result{Phase: "failed", Reason: "status_unavailable", Message: "Could not read the Fleet connection status."}
	}
	job, _ := state["switch"].(map[string]any)
	if job["state"] == "cancelled" {
		return nativedesktop.Result{Phase: "unconfigured"}
	}
	if expectedNode != "" && job["nodeId"] != expectedNode {
		return nativedesktop.Result{Phase: "unconfigured"}
	}
	configured := job != nil || state["tokenConfigured"] == true || state["registrationStatus"] == "registered"
	connection, _ := state["connection"].(map[string]any)
	if origin, ok := connection["centerUrl"].(string); ok && connection["centerType"] == "cloud" && !d.site.MatchesCenter(origin) {
		return nativedesktop.Result{Configured: configured, Phase: "reauthorize", Reason: "center_mismatch", Message: "This connection belongs to a different cloud site. Disconnect and authorize this site."}
	}
	reason, _ := state["connectionReason"].(string)
	if cause, ok := job["causeCode"].(string); ok && cause != "" {
		reason = cause
	}
	switch reason {
	case "FLEET_AUTH_REVOKED", "FLEET_NETWORK_KEY_EXPIRED", "FLEET_NETWORK_REAUTH_REQUIRED":
		return nativedesktop.Result{Configured: configured, Phase: "reauthorize", Reason: reason, Message: "Authorization expired or was revoked. Disconnect, then connect to authorize again."}
	case "FLEET_NETWORK_IDENTITY_ALREADY_BOUND", "FLEET_NETWORK_IDENTITY_MISMATCH", "FLEET_NETWORK_CONTROL_PLANE_CONFLICT":
		return nativedesktop.Result{Configured: configured, Phase: "failed", Reason: reason, Message: "Device identity conflict. Contact the original workspace administrator; do not reinstall."}
	case "FLEET_AGENT_UNAVAILABLE", "FLEET_AGENT_AUTH_FAILED", "FLEET_AGENT_NOT_CONFIGURED":
		return nativedesktop.Result{Configured: configured, Phase: "failed", Reason: reason, Message: "Local Fleet Agent is unavailable. Check service logs and restart services."}
	}
	if state["registrationStatus"] == "registered" && state["businessStatus"] == "available" {
		if expectedNode == "" || connection["nodeId"] == expectedNode {
			return nativedesktop.Result{Configured: configured, Phase: "connected", Connected: true}
		}
	}
	if job != nil {
		if code, ok := job["errorCode"].(string); ok && code != "" {
			return nativedesktop.Result{Configured: configured, Phase: "connecting", Reason: reason, Message: "Authorization saved. Connection is retrying; open logs for details."}
		}
		if job["state"] != "ready" {
			return nativedesktop.Result{Configured: configured, Phase: "connecting"}
		}
	}
	if configured {
		return nativedesktop.Result{Configured: configured, Phase: "reconnecting", Reason: reason, Message: "Cloud connection interrupted. Reconnecting automatically; local services remain available."}
	}
	return nativedesktop.Result{Phase: "unconfigured"}
}

func deviceFailure(message string) nativedesktop.Result {
	return nativedesktop.Result{Phase: "failed", Message: message}
}

func (d *nativeDesktop) setDeviceResult(device *nativeDevice, result nativedesktop.Result) {
	d.mu.Lock()
	defer d.mu.Unlock()
	device.result = result
}

func (d *nativeDesktop) waitForDevice(ctx context.Context, device *nativeDevice, ttl, interval time.Duration) {
	defer device.cancel()
	wait, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()
	form := url.Values{"action": {"poll"}, "id": {device.id}, "deviceCode": {device.code}}
	for ; wait.Err() == nil; sleepDevice(wait, interval) {
		reply, err := d.deviceRequest(wait, form)
		if err != nil || reply.Error == "temporarily_unavailable" {
			continue
		}
		switch {
		case reply.Error == "slow_down":
			interval += 5 * time.Second
		case reply.Error == "expired_token":
			d.setDeviceResult(device, deviceFailure("Authorization expired. Start a new authorization from Edge."))
			return
		case reply.State == "denied" || reply.State == "failed" || reply.Error != "":
			message := "Cloud authorization failed or was cancelled. Start a new authorization from Edge."
			switch reply.FailureReason {
			case "permission":
				message = "No permission to connect in this workspace. Use an authorized account or contact its administrator, then try again."
			case "quota":
				message = "Workspace device quota reached. Choose another workspace or contact its administrator, then try again."
			case "conflict":
				message = "Device binding conflict. Contact the original workspace administrator; do not reinstall."
			case "unavailable":
				message = "Cloud authorization service unavailable. Local services are unaffected. Try again later."
			}
			d.setDeviceResult(device, deviceFailure(message))
			return
		case reply.Grant != nil:
			// Approval renews the cloud session. Give a late approval time to
			// reach disk and register, independent of the original poll deadline.
			approved, stop := context.WithTimeout(ctx, ttl)
			defer stop()
			d.applyDeviceGrant(approved, device, reply.Grant)
			return
		}
	}
	if ctx.Err() == nil {
		d.setDeviceResult(device, deviceFailure("Authorization expired. Start a new authorization from Edge."))
		d.reportDeviceResult(device, "failed")
	}
}

func (d *nativeDesktop) applyDeviceGrant(ctx context.Context, device *nativeDevice, grant *deviceGrant) {
	d.setDeviceResult(device, nativedesktop.Result{Phase: "connecting"})
	for {
		d.fleetMu.Lock()
		connect, cancel := context.WithTimeout(ctx, deviceConnectTimeout)
		err := connect.Err()
		if err == nil && !d.site.MatchesCenter(grant.CloudOrigin) {
			err = cluster.ErrOnboardScope
		}
		if err == nil {
			err = d.ctx.App.Cluster.ConnectNativeDesktop(connect, grant.OnboardConnectionRequest, grant.ClaimID)
		}
		cancel()
		d.fleetMu.Unlock()
		if err == nil {
			break
		}
		reason, message := nativeConnectionFailure(err)
		switch reason {
		case "binding_conflict", "center_mismatch", "authorization_rejected":
			logx.WithContext(ctx).Errorf("Native Edge cloud connection failed after authorization: %s", reason)
			d.setDeviceResult(device, nativedesktop.Result{Phase: "failed", Reason: reason, Message: message})
			d.reportDeviceResult(device, "failed")
			return
		}
		// Keep the approved grant available if the first local write or network
		// configuration attempt fails.
		if !sleepDevice(ctx, 3*time.Second) {
			if ctx.Err() == context.DeadlineExceeded {
				logx.WithContext(ctx).Errorf("Native Edge authorization expired before the connection could be saved: %s", reason)
				d.setDeviceResult(device, deviceFailure("Authorization expired before the connection could be saved. Check Edge logs."))
			}
			return
		}
	}
	// The cloud discards its copy of the grant when it accepts this report.
	// ConnectNativeDesktop returns only after the local job has been saved.
	d.setDeviceResult(device, nativedesktop.Result{Configured: true, Phase: "connecting"})
	go d.reportDeviceResult(device, "connecting")
	for ; ctx.Err() == nil; sleepDevice(ctx, deviceReadinessPollInterval) {
		result := d.fleetDeviceStatus(ctx, grant.NodeID)
		switch result.Phase {
		case "connected":
			d.setDeviceResult(device, result)
			d.reportDeviceResult(device, "connected")
			return
		case "unconfigured", "reauthorize":
			if ctx.Err() == nil {
				d.setDeviceResult(device, result)
				d.reportDeviceResult(device, "failed")
			}
			return
		}
	}
}

func (d *nativeDesktop) reportDeviceResult(device *nativeDevice, state string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		if d.reportDevice(ctx, device, state) || !sleepDevice(ctx, 3*time.Second) {
			return
		}
	}
}

func (d *nativeDesktop) reportDevice(ctx context.Context, device *nativeDevice, state string) bool {
	reply, err := d.deviceRequest(ctx, url.Values{"action": {"report"}, "id": {device.id}, "deviceCode": {device.code}, "state": {state}})
	return err == nil && (reply.State == state || reply.Error == "expired_token" || reply.Error == "invalid_transition")
}

func (d *nativeDesktop) deviceRequest(ctx context.Context, form url.Values) (deviceReply, error) {
	var reply deviceReply
	form.Set("clientId", nativedesktop.ClientID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.site.CloudOrigin+nativedesktop.DevicePath, strings.NewReader(form.Encode()))
	if err != nil {
		return reply, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return reply, err
	}
	defer response.Body.Close()
	if response.StatusCode >= 500 {
		return reply, errDeviceServiceUnavailable
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 32<<10)).Decode(&reply); err != nil {
		return reply, err
	}
	if response.StatusCode >= 300 && reply.Error == "" {
		return reply, errors.New("cloud device authorization request failed")
	}
	return reply, nil
}

func sleepDevice(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func nativeConnectionFailure(err error) (string, string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, cluster.ErrFleetPeerUnavailable):
		return "center_unavailable", "Edge could not reach the cloud connection service. Check the network and start a new authorization."
	case errors.Is(err, repo.ErrConflict), errors.Is(err, cluster.ErrOnboardBinding):
		return "binding_conflict", "This device or cloud node already has a connection. Check the existing connection before trying again."
	case errors.Is(err, cluster.ErrOnboardScope), errors.Is(err, cluster.ErrFleetCenterType):
		return "center_mismatch", "The cloud site returned an incompatible connection. Check which site this Edge installation is configured to use."
	case errors.Is(err, cluster.ErrUnauthorized), errors.Is(err, cluster.ErrFleetAuthorizationRevoked):
		return "authorization_rejected", "The cloud connection service rejected the credentials. Connect again to authorize this device."
	case errors.Is(err, cluster.ErrFleetAgentUnavailable), errors.Is(err, cluster.ErrFleetAgentNotConfigured):
		return "agent_unavailable", "The local Fleet Agent is unavailable. Check Edge services and connect again."
	default:
		return "configuration_failed", "Check the Edge logs, then start a new authorization."
	}
}
