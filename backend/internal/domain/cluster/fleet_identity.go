package cluster

import (
	"backend/internal/domain/license"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/infra/privatefs"
	"backend/internal/repo"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type fleetInstallationIdentity struct {
	InstallationID string `json:"installationId"`
	PrivateKey     string `json:"privateKey"`
}

// Installation keys are host-owned runtime state, never database response data.
// O_EXCL prevents accidental replacement and copying state between instances.
func (s *Service) fleetIdentity() (fleetInstallationIdentity, error) {
	var identity fleetInstallationIdentity
	if !s.cfg.CollaborationEnabled || s.cfg.IdentityDir == "" {
		return identity, ErrInvalid
	}
	if err := os.MkdirAll(s.cfg.IdentityDir, 0700); err != nil {
		return identity, err
	}
	dir, err := os.Lstat(s.cfg.IdentityDir)
	if err != nil {
		return identity, err
	}
	if !dir.IsDir() || !privatefs.IsPrivate(s.cfg.IdentityDir, dir) {
		return identity, ErrInvalid
	}
	path := filepath.Join(s.cfg.IdentityDir, "installation.json")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || !privatefs.IsPrivate(path, info) {
			return identity, ErrInvalid
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return identity, err
		}
		if json.Unmarshal(raw, &identity) != nil {
			return identity, ErrInvalid
		}
		key, err := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
		if err != nil || len(key) != ed25519.PrivateKeySize || identity.InstallationID == "" {
			return identity, ErrInvalid
		}
		return identity, nil
	} else if !os.IsNotExist(err) {
		return identity, err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return identity, err
	}
	identity = fleetInstallationIdentity{InstallationID: uuid.NewString(), PrivateKey: base64.RawURLEncoding.EncodeToString(key)}
	raw, _ := json.Marshal(identity)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fleetInstallationIdentity{}, err
	}
	_, writeErr := file.Write(raw)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fleetInstallationIdentity{}, err
	}
	if err := privatefs.SyncDir(s.cfg.IdentityDir); err != nil {
		return fleetInstallationIdentity{}, err
	}
	return identity, nil
}
func (s *Service) CollaborationCurrent(ctx context.Context) (any, error) {
	result, conn, err := s.collaborationCurrentState()
	if err == nil {
		if agent, ok := s.localAgent.(localFleetNetwork); ok {
			network, e := agent.NetworkStatus(ctx)
			if e == nil {
				result["network"] = network
			} else {
				result["network"] = &fleetprotocol.NetworkStatus{State: "unavailable", ErrorCode: "FLEET_AGENT_UNAVAILABLE", CheckedAt: time.Now().UnixMilli()}
			}
		}
	}
	if err == nil {
		access, e := s.FleetAccess()
		if e != nil {
			return nil, e
		}
		result["access"] = access
		selection, e := repo.CollectionSyncScope(ctx)
		if e != nil {
			return nil, e
		}
		result["collectionScope"] = selection
	}
	if err == nil && !license.Default().IsHost() {
		if result["registrationStatus"] == "registered" {
			result["dataTransport"] = s.storageTransport(conn).name
		}
		if job, e := s.loadConnectionSwitch(); e == nil {
			if job.ManagementTransport != "" && job.State != "cancelled" {
				result["managementTransport"] = job.ManagementTransport
				result["managementStatus"] = "offline"
				result["reportTransport"] = job.Channels.Report
				result["reportCarrier"] = s.reportCarrier(job.Channels)
				result["reportStatus"] = "pending"
				if retry := s.management.retry.Load(); retry != nil && retry.binding == conn &&
					conn.NodeID == job.NodeID && conn.CenterID == job.CenterID && (job.State == "ready" || job.State == "verification") {
					result["managementRetry"] = retry
				}
				if conn.NodeID == job.NodeID && conn.CenterID == job.CenterID && s.managementReady(conn) {
					result["managementStatus"] = "online"
					if edge := s.management.edge.Load(); edge.Ready() {
						sent, failed := edge.LastReport()
						switch {
						case failed:
							result["reportStatus"] = "failed"
						case sent > 0 && time.Since(time.UnixMilli(sent)) > fleetlink.ReportFreshness:
							result["reportStatus"] = "stale"
						case sent > 0:
							result["reportStatus"] = "sent"
							result["reportSentAt"] = sent
						}
					}
				}
			}
			result["switch"] = map[string]any{"state": job.State, "networkMode": job.NetworkMode, "centerUrl": job.CenterURL, "nodeId": job.NodeID, "errorCode": job.ErrorCode, "causeCode": job.CauseCode, "updatedAt": job.UpdatedAt}
			switch job.State {
			case "cancelled":
				// The persisted binding can be reused on reauthorization. It is
				// no longer the active connection and must not be probed.
				delete(result, "connection")
				delete(result, "dataTransport")
				result["tokenConfigured"] = false
				result["registrationStatus"] = "unconfigured"
				result["businessStatus"] = "unavailable"
				return result, nil
			case "ready":
			default:
				if conn.CenterID != job.CenterID || conn.NodeID != job.NodeID {
					delete(result, "dataTransport")
				}
				result["tokenConfigured"] = true
				result["registrationStatus"] = "pending"
				result["businessStatus"] = "unavailable"
				result["connectionReason"] = "BUSINESS_REGISTRATION_PENDING"
				result["requestedConnection"] = map[string]any{"centerUrl": job.CenterURL, "nodeId": job.NodeID, "state": job.State}
				return result, nil
			}
		}
	}
	if err == nil && !license.Default().IsHost() && s.localAgent != nil {
		status, statusErr := s.localAgent.Status(ctx)
		if statusErr == nil && status.Configured {
			result["tokenConfigured"] = true
			requested := map[string]any{"centerUrl": status.CenterURL, "nodeId": status.FleetNodeID, "state": status.ConnectionState}
			result["requestedConnection"] = requested
			current, _ := result["connection"].(map[string]any)
			if current == nil || strings.TrimRight(fmt.Sprint(current["centerUrl"]), "/") != strings.TrimRight(status.CenterURL, "/") || current["nodeId"] != status.FleetNodeID {
				result["registrationStatus"] = "pending"
				result["businessStatus"] = "unavailable"
				result["connectionReason"] = "BUSINESS_REGISTRATION_PENDING"
				result["checkedAt"] = time.Now().UnixMilli()
				return result, nil
			}
		}
	}
	if err != nil || result["registrationStatus"] != "registered" || license.Default().IsHost() {
		return result, err
	}
	// Check both fresh token issuance and the selected data path even if
	// the independent management connection is already online.
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	probeErr := s.probeStorageTransport(probeCtx, conn)
	result["checkedAt"] = time.Now().UnixMilli()
	result["businessStatus"] = "available"
	if probeErr != nil {
		result["businessStatus"] = "unavailable"
		result["connectionReason"] = "FLEET_BUSINESS_CHECK_FAILED"
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			result["connectionReason"] = "FLEET_BUSINESS_CHECK_TIMEOUT"
		}
		var peer *fleetPeerError
		if errors.As(probeErr, &peer) {
			switch {
			case peer.Status == http.StatusUnauthorized && peer.Code == "FLEET_UNAUTHORIZED":
				result["connectionReason"] = "FLEET_AUTH_REVOKED"
			case peer.Status >= http.StatusInternalServerError:
				result["connectionReason"] = "FLEET_CLOUD_UNAVAILABLE"
			}
		}
	}
	return result, nil
}

// Read the public view and the probe destination from the same registration.
// A concurrent Center switch must never display another Center's probe result.
func (s *Service) collaborationCurrentState() (map[string]any, storageConnection, error) {
	var conn storageConnection
	if !s.cfg.CollaborationEnabled {
		return map[string]any{"enabled": false, "registrationStatus": "unconfigured"}, conn, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	if err != nil {
		return nil, conn, err
	}
	key, _ := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	public := ed25519.PrivateKey(key).Public().(ed25519.PublicKey)
	result := map[string]any{"enabled": true, "installationId": identity.InstallationID, "keyId": digest(public), "publicKey": base64.RawURLEncoding.EncodeToString(public), "endpoint": s.cfg.NodeAPIBaseURL, "registrationStatus": "unconfigured"}
	raw, readErr := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json"))
	if readErr == nil {
		var connection map[string]any
		if json.Unmarshal(raw, &connection) != nil || json.Unmarshal(raw, &conn) != nil {
			return nil, conn, ErrInvalid
		}
		result["connection"] = connection
		delete(connection, "channels")
		result["registrationStatus"] = "registered"
	} else if !os.IsNotExist(readErr) {
		return nil, conn, readErr
	}
	return result, conn, nil
}

// Configure uses the standard OS route and TLS verification. It never executes
// tailscale commands, accepts remote administrator keys or forwards Cookies.
func (s *Service) ConfigureCollaboration(ctx context.Context, centerURL, nodeID, code, networkNodeID string) (any, error) {
	if license.Default().IsHost() {
		return nil, ErrHostCannotConnect
	}
	if !s.legacyEnrollmentAllowed() {
		return nil, ErrUnauthorized
	}
	center, err := url.Parse(centerURL)
	if err != nil || center.Scheme != "https" || center.Hostname() == "" || center.User != nil || center.RawQuery != "" || center.Fragment != "" || (center.Path != "" && center.Path != "/") {
		return nil, ErrInvalid
	}
	local, parseErr := url.Parse(s.cfg.NodeAPIBaseURL)
	if parseErr != nil || local.Scheme != "https" || local.Hostname() == "" || local.User != nil || local.RawQuery != "" || local.Fragment != "" || (local.Path != "" && local.Path != "/") || nodeID == "" || len(code) != 43 || len(networkNodeID) > 128 {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	if err != nil {
		return nil, err
	}
	endpoint, pin, err := s.connectionEndpointForMode(ctx, fleetprotocol.NetworkModeDirect)
	if err != nil {
		return nil, err
	}
	var previous fleetCenterRegistration
	if raw, readErr := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json")); readErr == nil {
		if json.Unmarshal(raw, &previous) != nil || previous.CenterID == "" || previous.CenterPublicKey == "" ||
			previous.CenterURL != centerURL || previous.NodeID != nodeID {
			return nil, ErrInvalid
		}
		if previous.ManagementTransport != "" {
			return nil, ErrUnauthorized
		}
		if pin == "" || previous.LocalEnrollmentPin == pin || previous.NetworkMode == fleetprotocol.NetworkModeTailscale {
			return previous, nil
		}
		// A fresh enrollment code repairs a legacy unpinned endpoint or renews a
		// changed local key while retaining the registered installation identity.
	} else if !os.IsNotExist(readErr) {
		return nil, readErr
	}
	key, _ := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	public := ed25519.PrivateKey(key).Public().(ed25519.PublicKey)
	proof := FleetEnrollmentProof{TLSFingerprint: pin, InstallationID: identity.InstallationID, NodeID: nodeID, EnrollmentCode: code, PublicKey: base64.RawURLEncoding.EncodeToString(public), Endpoint: endpoint, NetworkNodeID: networkNodeID, Timestamp: time.Now().UnixMilli(), Nonce: uuid.NewString()}
	pendingPath := filepath.Join(s.cfg.IdentityDir, "enrollment-pending.json")
	if raw, readErr := os.ReadFile(pendingPath); readErr == nil {
		var pending struct {
			CenterURL string               `json:"centerUrl"`
			Proof     FleetEnrollmentProof `json:"proof"`
		}
		if json.Unmarshal(raw, &pending) != nil {
			return nil, ErrInvalid
		}
		if pending.CenterURL == centerURL && pending.Proof.NodeID == nodeID && pending.Proof.EnrollmentCode == code && pending.Proof.NetworkNodeID == networkNodeID {
			proof = pending.Proof
		} else {
			return nil, ErrInvalid
		}
	} else if !os.IsNotExist(readErr) {
		return nil, readErr
	} else {
		if err := writeFleetState(s.cfg.IdentityDir, "enrollment-pending.json", map[string]any{"centerUrl": centerURL, "proof": proof}); err != nil {
			return nil, err
		}
	}
	body, _ := json.Marshal(proof)
	signature := ed25519.Sign(ed25519.PrivateKey(key), append([]byte("tier0-fleet-enrollment-v1\n"), body...))
	body, _ = json.Marshal(FleetEnrollRequest{Proof: proof, Signature: base64.RawURLEncoding.EncodeToString(signature)})
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if s.cfg.TLSCAFile != "" {
		pem, err := os.ReadFile(s.cfg.TLSCAFile)
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, ErrInvalid
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // Overlay traffic follows host routes, never a public proxy.
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	defer transport.CloseIdleConnections()
	client := http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(centerURL, "/")+"/api/node/v1/fleet/execution/enroll", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 16385))
	if err != nil || len(raw) > 16384 {
		return nil, ErrInvalid
	}
	if response.StatusCode != 200 {
		return nil, ErrUnauthorized
	}
	var result struct {
		Data struct {
			CenterID             string `json:"centerId"`
			CenterPublicKey      string `json:"centerPublicKey"`
			NodeID               string `json:"nodeId"`
			KeyID                string `json:"keyId"`
			RegistrationStatus   string `json:"registrationStatus"`
			RegisteredAt         int64  `json:"registeredAt"`
			BusinessEndpoint     string `json:"businessEndpoint,omitempty"`
			CenterTLSFingerprint string `json:"centerTlsFingerprint,omitempty"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &result) != nil || result.Data.NodeID != nodeID || result.Data.KeyID != digest(public) || result.Data.RegistrationStatus != "registered" {
		return nil, ErrUnauthorized
	}
	centerKey, keyErr := base64.RawURLEncoding.DecodeString(result.Data.CenterPublicKey)
	if keyErr != nil || len(centerKey) != ed25519.PublicKeySize || result.Data.CenterID == "" {
		return nil, ErrUnauthorized
	}
	if previous.CenterID != "" && (previous.CenterID != result.Data.CenterID || previous.CenterPublicKey != result.Data.CenterPublicKey) {
		return nil, ErrUnauthorized
	}
	if (result.Data.BusinessEndpoint == "") != (result.Data.CenterTLSFingerprint == "") ||
		(previous.CenterTLSFingerprint != "" && result.Data.CenterTLSFingerprint == "") {
		return nil, ErrUnauthorized
	}
	if result.Data.BusinessEndpoint != "" {
		if err = s.validateNetworkEndpoint(ctx, FleetEnrollmentProof{
			Endpoint: result.Data.BusinessEndpoint, TLSFingerprint: result.Data.CenterTLSFingerprint,
		}); err != nil {
			return nil, ErrUnauthorized
		}
	}
	registeredAt := result.Data.RegisteredAt
	if registeredAt == 0 {
		registeredAt = time.Now().UnixMilli()
	}
	registration := fleetCenterRegistration{
		CenterType: "enterprise", NetworkMode: fleetprotocol.NetworkModeDirect,
		CenterID: result.Data.CenterID, CenterPublicKey: result.Data.CenterPublicKey,
		CenterURL: centerURL, NodeID: nodeID, KeyID: result.Data.KeyID, RegisteredAt: registeredAt,
		BusinessEndpoint: result.Data.BusinessEndpoint, CenterTLSFingerprint: result.Data.CenterTLSFingerprint,
		LocalEnrollmentPin: proof.TLSFingerprint,
	}
	if err := s.commitCenterConnection(ctx, registration); err != nil {
		return nil, err
	}
	if err := os.Remove(pendingPath); err != nil {
		return nil, err
	}
	return result.Data, nil
}

func writeFleetState(dir, name string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".fleet-state-")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if _, err = file.Write(raw); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	return privatefs.SyncDir(dir)
}
