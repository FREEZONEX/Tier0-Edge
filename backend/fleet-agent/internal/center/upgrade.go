package center

import (
	"backend/fleet-agent/internal/config"
	"backend/internal/fleetprotocol"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var upgradeOperationID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,127}$`)
var upgradeVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
var upgradeErrorCode = regexp.MustCompile(`^(?:FLEET_)?UPGRADE_[A-Z_]{1,80}$`)
var upgradePhase = regexp.MustCompile(`^[A-Za-z0-9_-]{0,64}$`)

func safeUpgradeCode(value string) string {
	if value == "" {
		return ""
	}
	if !upgradeErrorCode.MatchString(value) {
		return "FLEET_UPGRADE_OPERATION_FAILED"
	}
	if strings.HasPrefix(value, "UPGRADE_") {
		return "FLEET_" + value
	}
	return value
}

// The URL and private token come exclusively from the matching supervisor's
// inherited environment. Cloud input can select neither a URL nor a local path.
var upgradeLocalClient = &http.Client{
	Timeout:       8 * time.Second,
	Transport:     &http.Transport{Proxy: nil, ResponseHeaderTimeout: 8 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func decodeUpgradePayload(raw json.RawMessage, value any) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(value) == nil && decoder.Decode(new(any)) == io.EOF
}

func localUpgradeEndpoint(action string) (string, string, bool) {
	u, err := url.Parse(os.Getenv("TIER0_RUNTIME_URL"))
	token := os.Getenv("TIER0_RUNTIME_TOKEN")
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || token == "" {
		return "", "", false
	}
	if _, _, err = net.SplitHostPort(u.Host); err != nil {
		return "", "", false
	}
	u.Path = "/upgrade/" + action

	return u.String(), token, true
}

func managementUpgrade(cfg config.Config, observer *upgradeObserver, wrapper fleetprotocol.ManagementRequest, w http.ResponseWriter, r *http.Request) {
	action := strings.TrimPrefix(r.URL.Path, fleetprotocol.ManagementUpgradePrefix)
	if action != "check" && action != "start" && action != "status" {
		writeManagementError(w, 404, "FLEET_UPGRADE_NOT_FOUND")
		return
	}
	binding, authorized := managementIdentity(cfg, r.Header.Get("Authorization"), "management.upgrade."+action, "node")
	if wrapper.ResourceID != "node" || !authorized {
		writeManagementError(w, 401, "FLEET_UPGRADE_UNAUTHORIZED")
		return
	}
	var operationID string
	var requestedTarget *fleetprotocol.UpgradeVersion
	switch action {
	case "check":
		var payload map[string]json.RawMessage
		if !decodeUpgradePayload(wrapper.Payload, &payload) || payload == nil || len(payload) != 0 {
			writeManagementError(w, 400, "FLEET_UPGRADE_INVALID_REQUEST")
			return
		}
	case "start":
		var request fleetprotocol.UpgradeStartRequest
		if !decodeUpgradePayload(wrapper.Payload, &request) || !upgradeOperationID.MatchString(request.OperationID) || !upgradeVersion.MatchString(request.TargetVersion) || len(request.TargetDigest) != 64 || strings.Trim(request.TargetDigest, "0123456789abcdef") != "" {
			writeManagementError(w, 400, "FLEET_UPGRADE_INVALID_REQUEST")
			return
		}
		operationID = request.OperationID
		requestedTarget = &fleetprotocol.UpgradeVersion{Version: request.TargetVersion, Revision: request.TargetRevision, Digest: request.TargetDigest}
	case "status":
		var request fleetprotocol.UpgradeStatusRequest
		if !decodeUpgradePayload(wrapper.Payload, &request) || !upgradeOperationID.MatchString(request.OperationID) {
			writeManagementError(w, 400, "FLEET_UPGRADE_INVALID_REQUEST")
			return
		}
		operationID = request.OperationID
	}
	endpoint, token, ok := localUpgradeEndpoint(action)
	if !ok {
		writeManagementError(w, 503, "FLEET_UPGRADE_UNAVAILABLE")
		return
	}
	budget := 8 * time.Second
	if action == "check" {
		budget = 6 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), budget)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(wrapper.Payload))
	if err != nil {
		writeManagementError(w, 503, "FLEET_UPGRADE_UNAVAILABLE")
		return
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	response, err := upgradeLocalClient.Do(request)
	// A broken response (including a truncated 200) leaves acceptance
	// unknown. Only follow the original operation, never issue another start.
	if action == "start" && (err != nil || response.StatusCode < 400 || response.StatusCode >= 500) {
		defer func() {
			if operationID != "" {
				observer.follow(binding, operationID, requestedTarget)
			}
		}()
	}
	if err != nil {
		writeManagementError(w, 503, "FLEET_UPGRADE_UNAVAILABLE")
		return
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		writeManagementError(w, 502, "FLEET_UPGRADE_INVALID_RESPONSE")
		return
	}
	if response.StatusCode != 200 {
		var failure struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &failure) != nil || !upgradeErrorCode.MatchString(failure.Code) {
			failure.Code = "FLEET_UPGRADE_UNAVAILABLE"
		}
		if strings.HasPrefix(failure.Code, "UPGRADE_") {
			failure.Code = "FLEET_" + failure.Code
		}
		status := response.StatusCode
		if status != 400 && status != 401 && status != 403 && status != 404 && status != 409 && status != 422 && status != 503 {
			status = 502
		}
		writeManagementError(w, status, failure.Code)
		return
	}
	var result any
	if action == "check" {
		var check fleetprotocol.UpgradeCheck
		if json.Unmarshal(raw, &check) != nil || (check.Eligible && check.Target == nil) {
			writeManagementError(w, 502, "FLEET_UPGRADE_INVALID_RESPONSE")
			return
		}
		check.Reason = safeUpgradeCode(check.Reason)
		if check.ActiveOperation != nil {
			if !validUpgradeReceipt(*check.ActiveOperation, check.ActiveOperation.OperationID, nil) {
				writeManagementError(w, 502, "FLEET_UPGRADE_INVALID_RESPONSE")
				return
			}
			check.ActiveOperation.ErrorCode = safeUpgradeCode(check.ActiveOperation.ErrorCode)
			observer.observe(binding, *check.ActiveOperation)
		}
		result = check
	} else {
		var operation fleetprotocol.UpgradeOperation
		if json.Unmarshal(raw, &operation) != nil || !validUpgradeReceipt(operation, operationID, requestedTarget) {
			writeManagementError(w, 502, "FLEET_UPGRADE_INVALID_RESPONSE")
			return
		}
		operation.ErrorCode = safeUpgradeCode(operation.ErrorCode)
		observer.observe(binding, operation)
		operationID = ""
		result = operation
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Code int `json:"code"`
		Data any `json:"data"`
	}{200, result})
}

func validUpgradeReceipt(operation fleetprotocol.UpgradeOperation, operationID string, target *fleetprotocol.UpgradeVersion) bool {
	if operation.OperationID != operationID || !upgradeOperationID.MatchString(operation.OperationID) || operation.UpdatedAt <= 0 || operation.Target == nil || !upgradePhase.MatchString(operation.Phase) {
		return false
	}
	switch operation.State {
	case "queued", "running", "succeeded", "rolledBack", "failed":
	default:
		return false
	}
	if target != nil && *operation.Target != *target {
		return false
	}
	if operation.State == "succeeded" && (operation.ObservedVersion == nil || *operation.ObservedVersion != *operation.Target) {
		return false
	}
	return true
}
