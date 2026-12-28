package center

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"backend/fleet-agent/internal/config"
	"backend/fleet-agent/internal/hostinfo"
	"backend/fleet-agent/internal/managedruntime"
	"backend/fleet-agent/internal/printerdiag"
	"backend/internal/fleetprotocol"
	"backend/internal/infra/privatefs"
	"backend/internal/runtimeenv"
)

// Management terminates TLS in the Agent. The existing business listener stays
// an opaque TCP forwarder; no Backend or database request is made here.
func startNativeManagement(node *nativeNetworkNode, cfg config.Config) error {
	if node.management != nil {
		return nil
	}
	if cfg.IdentityDir == "" || !filepath.IsAbs(cfg.IdentityDir) {
		return errors.New("FLEET_MANAGEMENT_IDENTITY_UNAVAILABLE")
	}
	path := filepath.Join(cfg.IdentityDir, "ingress.pem")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !privatefs.IsPrivate(path, info) {
		return errors.New("FLEET_MANAGEMENT_TLS_UNAVAILABLE")
	}
	cert, err := tls.LoadX509KeyPair(path, path)
	if err != nil || len(cert.Certificate) == 0 {
		return errors.New("FLEET_MANAGEMENT_TLS_UNAVAILABLE")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || time.Now().Before(leaf.NotBefore) || time.Now().After(leaf.NotAfter) {
		return errors.New("FLEET_MANAGEMENT_TLS_UNAVAILABLE")
	}
	listener, err := node.server.Listen("tcp", fmt.Sprintf(":%d", fleetprotocol.DefaultNetworkManagementPort))
	if err != nil {
		return errors.New("FLEET_MANAGEMENT_LISTEN_FAILED")
	}
	server := &http.Server{
		Handler:           managementHandler(cfg, &node.upgrade),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 * 1024,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		// TLS errors can contain peer input. Only fixed management diagnostics
		// are emitted by the network reconciler.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	node.management = server
	go func() { _ = server.Serve(tls.NewListener(listener, server.TLSConfig)) }()
	return nil
}

func managementHandler(cfg config.Config, observer *upgradeObserver) http.Handler {
	provider := managedruntime.New(nil)
	printers := printerdiag.NewService()
	networkGate := make(chan struct{}, 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if (r.URL.Path != fleetprotocol.ManagementGetPath && r.URL.Path != fleetprotocol.ManagementHostDiskPath && r.URL.Path != fleetprotocol.ManagementHostNetworkPath && r.URL.Path != fleetprotocol.ManagementRuntimePath && !strings.HasPrefix(r.URL.Path, fleetprotocol.ManagementUpgradePrefix)) || r.URL.RawQuery != "" {
			writeManagementError(w, http.StatusNotFound, "FLEET_MANAGEMENT_NOT_FOUND")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeManagementError(w, http.StatusMethodNotAllowed, "FLEET_MANAGEMENT_METHOD_INVALID")
			return
		}
		var req fleetprotocol.ManagementRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF {
			code := "FLEET_MANAGEMENT_INVALID_REQUEST"
			if strings.HasPrefix(r.URL.Path, fleetprotocol.ManagementUpgradePrefix) {
				code = "FLEET_UPGRADE_INVALID_REQUEST"
			}
			writeManagementError(w, http.StatusBadRequest, code)
			return
		}
		if r.URL.Path == fleetprotocol.ManagementRuntimePath {
			managementRuntime(cfg, provider, req, w, r)
			return
		}
		if r.URL.Path == fleetprotocol.ManagementHostNetworkPath {
			managementHostNetwork(cfg, printers, networkGate, req, w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, fleetprotocol.ManagementUpgradePrefix) {
			managementUpgrade(cfg, observer, req, w, r)
			return
		}
		scope := fleetprotocol.ManagementGetScope
		if r.URL.Path == fleetprotocol.ManagementHostDiskPath {
			scope = fleetprotocol.ManagementHostDiskScope
		}
		if req.ResourceID != "node" || !authorizeManagement(cfg, r.Header.Get("Authorization"), scope, req.ResourceID) {
			writeManagementError(w, http.StatusUnauthorized, "FLEET_UNAUTHORIZED")
			return
		}
		// This fixed read has no request fields. Bound and reject malformed or
		// nonempty payloads rather than introducing command/forwarding semantics.
		var request map[string]json.RawMessage
		if json.Unmarshal(req.Payload, &request) != nil || request == nil || len(request) != 0 {
			writeManagementError(w, http.StatusBadRequest, "FLEET_MANAGEMENT_INVALID_REQUEST")
			return
		}
		var view any
		if r.URL.Path == fleetprotocol.ManagementHostDiskPath {
			disk, err := hostinfo.CollectDiskSpace(cfg.DataDir)
			if err != nil {
				writeManagementError(w, http.StatusServiceUnavailable, "FLEET_HOST_DISK_UNAVAILABLE")
				return
			}
			view = disk
		} else {
			view = managementSnapshot(cfg)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			Code int `json:"code"`
			Data any `json:"data"`
		}{http.StatusOK, view})
	})
}

// Read the pinned enrollment on every request, so a cleared or switched binding
// immediately stops trusting its former center. Never fall back to a local token.
func authorizeManagement(cfg config.Config, authorization, scope, resource string) bool {
	_, ok := managementIdentity(cfg, authorization, scope, resource)
	return ok
}

func managementIdentity(cfg config.Config, authorization, scope, resource string) (fleetprotocol.LocalUpgrade, bool) {
	var identityBinding fleetprotocol.LocalUpgrade
	if !cfg.DesiredConnected || !strings.HasPrefix(authorization, "Bearer ") {
		return identityBinding, false
	}
	var connection struct {
		RegisteredAt    int64  `json:"registeredAt"`
		CenterID        string `json:"centerId"`
		CenterPublicKey string `json:"centerPublicKey"`
		NodeID          string `json:"nodeId"`
	}
	var identity struct {
		InstallationID string `json:"installationId"`
	}
	if readManagementState(cfg.IdentityDir, "connection.json", &connection) != nil || connection.CenterID == "" || connection.NodeID == "" || connection.NodeID != cfg.FleetNodeID || readManagementState(cfg.IdentityDir, "installation.json", &identity) != nil || identity.InstallationID == "" {
		return identityBinding, false
	}
	claims, err := fleetprotocol.VerifyServiceToken(strings.TrimPrefix(authorization, "Bearer "), connection.CenterPublicKey)
	identityBinding = fleetprotocol.LocalUpgrade{CenterID: connection.CenterID, NodeID: connection.NodeID, InstallationID: identity.InstallationID, RegisteredAt: connection.RegisteredAt}
	return identityBinding, err == nil && claims.Issuer == connection.CenterID && claims.Subject == "center:"+connection.CenterID && claims.Audience == identity.InstallationID && claims.Scope == scope && claims.ResourceID == resource
}

var managementRuntimeError = regexp.MustCompile(`^RUNTIME_[A-Z_]{1,80}$`)

func writeManagementError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code  int `json:"code"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}{Code: status, Error: struct {
		Code string `json:"code"`
	}{code}})
}

func managementRuntime(cfg config.Config, provider fleetprotocol.RuntimeProvider, wrapper fleetprotocol.ManagementRequest, w http.ResponseWriter, r *http.Request) {
	var req fleetprotocol.RuntimeRequest
	decoder := json.NewDecoder(bytes.NewReader(wrapper.Payload))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&req) != nil || decoder.Decode(new(any)) != io.EOF || req.OperationID != "" || req.Verb != "" {
		writeManagementError(w, http.StatusBadRequest, "RUNTIME_INVALID_REQUEST")
		return
	}
	scope, resource := fleetprotocol.ManagementRuntimeListScope, "node"
	if req.Action == "logs" {
		scope, resource = fleetprotocol.ManagementRuntimeLogsScope, req.ResourceID
	} else if req.Action != "list" || req.ResourceID != "" || req.Tail != 0 {
		writeManagementError(w, http.StatusBadRequest, "RUNTIME_INVALID_REQUEST")
		return
	}
	if wrapper.ResourceID != resource {
		writeManagementError(w, http.StatusBadRequest, "RUNTIME_INVALID_REQUEST")
		return
	}
	if !authorizeManagement(cfg, r.Header.Get("Authorization"), scope, resource) {
		writeManagementError(w, http.StatusUnauthorized, "FLEET_UNAUTHORIZED")
		return
	}
	result, err := fleetprotocol.ExecuteRuntime(r.Context(), provider, req)
	if err != nil {
		code := err.Error()
		if !managementRuntimeError.MatchString(code) {
			code = "RUNTIME_OPERATION_FAILED"
		}
		status := http.StatusBadRequest
		if code == fleetprotocol.ErrorCodeK3sRuntimeUnsupported {
			status = http.StatusNotImplemented
		}
		writeManagementError(w, status, code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Code int `json:"code"`
		Data any `json:"data"`
	}{http.StatusOK, result})
}

func readManagementState(dir, name string, value any) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !privatefs.IsPrivate(dir, info) {
		return errors.New("FLEET_MANAGEMENT_IDENTITY_UNAVAILABLE")
	}
	path := filepath.Join(dir, name)
	info, err = os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !privatefs.IsPrivate(path, info) || info.Size() > 64*1024 {
		return errors.New("FLEET_MANAGEMENT_IDENTITY_UNAVAILABLE")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, value)
}

func managementSnapshot(cfg config.Config) fleetprotocol.ManagementStatus {
	id := runtimeenv.Identity()
	version := runtimeenv.BuildVersion
	if version == "dev" {
		if installed := strings.TrimSpace(os.Getenv("PRODUCT_VERSION")); installed != "" {
			version = installed
		}
	}
	revision, _ := strconv.ParseUint(strings.TrimSpace(os.Getenv(runtimeenv.NativePackageRevisionEnv)), 10, 32)
	view := fleetprotocol.ManagementStatus{
		Edition: id.Edition, Deployment: id.Deployment, Platform: id.Platform,
		ProductVersion: version, ProductRevision: uint32(revision), CodeVersion: runtimeenv.BuildRevision,
		AgentVersion: cfg.AgentVersion, CheckedAt: time.Now().UnixMilli(),
		Agent: fleetprotocol.ManagementAgentStatus{State: "online", ProtocolVersion: fleetprotocol.ProtocolVersion},
	}
	// Edge no longer exposes an owner SSH switch. Enrollment, scoped management
	// authentication and the terminal's trusted-CA certificate checks still apply.
	if runtimeenv.IsEdge() {
		view.Access.AllowSSH = true
		view.Diagnostics.SSHConsentState = "default"
		return view
	}
	// Match FleetAccess's existing default. Malformed/unreadable consent never
	// turns into permission; report it distinctly and deny remote SSH.
	access := fleetprotocol.ManagementAccess{}
	var consent struct {
		AllowSSH *bool `json:"allowSSH"`
	}
	err := readManagementState(cfg.IdentityDir, "remote-access.json", &consent)
	view.Diagnostics.SSHConsentState = "configured"
	if os.IsNotExist(err) {
		access.AllowSSH = true
		view.Diagnostics.SSHConsentState = "default"
	} else if err != nil || consent.AllowSSH == nil {
		view.Diagnostics.SSHConsentState = "unavailable"
	} else {
		access.AllowSSH = *consent.AllowSSH
	}
	view.Access = access
	return view
}
