package center

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"backend/fleet-agent/internal/config"
	"backend/fleet-agent/internal/hostnet"
	"backend/fleet-agent/internal/printerdiag"
	"backend/internal/fleetprotocol"
)

func managementHostNetwork(cfg config.Config, printers *printerdiag.Service, gate chan struct{}, wrapper fleetprotocol.ManagementRequest, w http.ResponseWriter, r *http.Request) {
	if wrapper.ResourceID != "node" || !authorizeManagement(cfg, r.Header.Get("Authorization"), fleetprotocol.ManagementHostNetworkScope, "node") {
		writeManagementError(w, http.StatusUnauthorized, "FLEET_UNAUTHORIZED")
		return
	}
	if !managementSnapshot(cfg).Access.AllowSSH {
		writeManagementError(w, http.StatusForbidden, "EDGE_SSH_DISABLED")
		return
	}
	var request fleetprotocol.HostNetworkRequest
	if !decodeUpgradePayload(wrapper.Payload, &request) || hostnet.ValidateRequest(request) != nil {
		writeManagementError(w, http.StatusBadRequest, "FLEET_HOST_NETWORK_INVALID_REQUEST")
		return
	}
	select {
	case gate <- struct{}{}:
		defer func() { <-gate }()
	default:
		writeManagementError(w, http.StatusConflict, "FLEET_HOST_NETWORK_BUSY")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), hostnet.DiagnosticTimeout)
	defer cancel()
	result := fleetprotocol.NetworkDiagnostic{Outcome: "unavailable", CheckedAt: time.Now().UnixMilli()}
	var err error
	switch request.Operation {
	case "discoverPrinters":
		discovery, e := printers.Discover(ctx)
		err = e
		items := discovery.Printers
		if items == nil {
			items = []fleetprotocol.NetworkPrinter{}
		}
		result = fleetprotocol.NetworkDiagnostic{Outcome: discovery.Outcome, CheckedAt: discovery.CheckedAt, Printers: &items}
	case "printerStatus":
		status, e := printers.Status(ctx, request.PrinterID)
		err = e
		result = fleetprotocol.NetworkDiagnostic{Outcome: status.Outcome, CheckedAt: status.CheckedAt, Printer: status.Printer}
	default:
		result, err = hostnet.Diagnose(ctx, request)
	}
	if err != nil {
		if errors.Is(err, hostnet.ErrDenied) {
			writeManagementError(w, http.StatusForbidden, "FLEET_HOST_NETWORK_TARGET_DENIED")
			return
		}
		if errors.Is(err, hostnet.ErrInvalid) {
			writeManagementError(w, http.StatusBadRequest, "FLEET_HOST_NETWORK_INVALID_REQUEST")
			return
		}
		// 依赖、系统权限或发现能力不可用时，不伪装成设备不可达。
		result = fleetprotocol.NetworkDiagnostic{Outcome: "unavailable", CheckedAt: time.Now().UnixMilli()}
		if request.Operation == "discoverPrinters" {
			items := []fleetprotocol.NetworkPrinter{}
			result.Printers = &items
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Code int                             `json:"code"`
		Data fleetprotocol.NetworkDiagnostic `json:"data"`
	}{http.StatusOK, result})
}
