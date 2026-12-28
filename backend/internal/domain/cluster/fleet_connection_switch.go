package cluster

import (
	"backend/internal/runtimeenv"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"backend/internal/domain/license"
	"backend/internal/fleetlink"
	"backend/internal/fleetprotocol"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var errWaitingForManagement = errors.New("waiting for outbound Fleet session")
var ErrFleetCenterType = errors.New("fleet.edge.centerTypeMismatch")

type fleetConnectionSwitch struct {
	Channels            fleetlink.Plan    `json:"channels,omitzero"`
	ManagementTransport string            `json:"managementTransport,omitempty"`
	Challenge           string            `json:"challenge,omitempty"`
	ChallengeAt         int64             `json:"challengeAt,omitempty"`
	DesktopWorkspace    *DesktopWorkspace `json:"desktopWorkspace,omitempty"`
	OnboardScope        *OnboardScope     `json:"onboardScope,omitempty"`
	DesktopClaimID      string            `json:"desktopClaimId,omitempty"`
	NetworkMode         string            `json:"networkMode,omitempty"`
	Token               string            `json:"token,omitempty"` // private runtime journal only; never returned to the browser
	CenterURL           string            `json:"centerUrl"`
	NodeID              string            `json:"nodeId"`
	CenterID            string            `json:"centerId"`
	CenterPublicKey     string            `json:"centerPublicKey"`
	State               string            `json:"state"`
	ErrorCode           string            `json:"errorCode,omitempty"`
	CauseCode           string            `json:"causeCode,omitempty"`
	UpdatedAt           int64             `json:"updatedAt"`
}

func (s *Service) loadConnectionSwitch() (fleetConnectionSwitch, error) {
	var job fleetConnectionSwitch
	raw, err := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection-switch.json"))
	if err == nil {
		err = json.Unmarshal(raw, &job)
	}
	return job, err
}
func (s *Service) bootstrapConnection(ctx context.Context, token fleetprotocol.ConnectionToken, action, networkID string, selected ...*fleetConnectionSwitch) (fleetCenterRegistration, error) {
	var result fleetCenterRegistration
	if !fleetprotocol.ValidCenterNetworkMode(token.CenterType, token.NetworkMode) {
		return result, ErrFleetCenterType
	}
	if token.UsesEnterpriseOverlay() && (!runtimeenv.IsK3s() || s.cfg.IngressTLSKeyFile == "") {
		return result, ErrFleetCenterType
	}
	if s.cfg.ManagedFleetTLS() && token.FleetBootstrapURL == "" {
		return result, ErrInvalid
	}
	origin := strings.TrimRight(token.HTTPBaseURL, "/")
	if token.FleetBootstrapURL != "" {
		origin = token.FleetBootstrapURL
		// A managed Fleet endpoint bootstraps with CA and hostname validation.
		// A stale pin from an earlier registration must not gate re-enrollment.
		ctx = context.WithValue(ctx, fleetBootstrapTLSKey{}, true)
	}
	if validateFleetEnrollmentEndpoint(origin) != nil {
		return result, ErrInvalid
	}
	s.mu.Lock()
	identity, err := s.fleetIdentity()
	s.mu.Unlock()
	if err != nil {
		return result, err
	}
	key, _ := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	proof := FleetEnrollmentProof{InstallationID: identity.InstallationID, NodeID: token.NodeID, PublicKey: base64.RawURLEncoding.EncodeToString(ed25519.PrivateKey(key).Public().(ed25519.PublicKey)), Endpoint: s.cfg.NodeAPIBaseURL, NetworkNodeID: networkID, Timestamp: time.Now().UnixMilli(), Nonce: uuid.NewString()}
	negotiate := token.CenterType == "enterprise" || token.CenterType == "cloud" && token.NetworkBootstrapURL != ""
	if negotiate {
		proof.DataTransport = s.cfg.DataTransport
		if action == "prepare" {
			proof.ManagementTransport = s.managementPreference()
			proof.Endpoint = ""
		}
		if len(selected) > 0 && selected[0].ManagementTransport != "" {
			proof.ManagementTransport = selected[0].ManagementTransport
			proof.Channels = selected[0].Channels
			proof.CenterID = selected[0].CenterID
			proof.Endpoint = ""
			if action == "register" {
				proof.Challenge = selected[0].Challenge
			}
		}
	}
	if action == "register" || action == "verify" {
		switch {
		case token.CenterType == "cloud" && proof.ManagementTransport == fleetlink.WSS:
			// advanceConnectionSwitch obtains networkID from the online Agent.
			// SaaS resolves its address from Headscale and still pins its TLS key.
			if networkID == "" || s.cfg.IngressTLSCertFile == "" {
				return result, ErrInvalid
			}
			proof.Endpoint = ""
			proof.TLSFingerprint, err = s.fleetIngressPin()
		case proof.ManagementTransport == "" || token.CenterType == "cloud":
			proof.Endpoint, proof.TLSFingerprint, err = s.connectionEndpointForMode(ctx, token.NetworkMode)
		}
		if err != nil {
			return result, err
		}
	}
	req := FleetConnectionBootstrapRequest{Action: action, ClientID: token.ClientID, Proof: proof, Signature: base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, proof.SigningBytes(action)))}
	body, _ := json.Marshal(req)
	header := http.Request{Header: make(http.Header)}
	header.SetBasicAuth(token.Username, token.Password)
	raw, err := s.fleetHTTPHeaders(ctx, origin+"/api/node/v1/fleet/connection/bootstrap", "", body, map[string]string{"Authorization": header.Header.Get("Authorization")})
	if err != nil {
		return result, err
	}
	if json.Unmarshal(raw, &result) != nil || result.CenterID == "" || result.NodeID != token.NodeID || result.KeyID != digest(ed25519.PrivateKey(key).Public().(ed25519.PublicKey)) {
		return result, ErrUnauthorized
	}
	public, e := base64.RawURLEncoding.DecodeString(result.CenterPublicKey)
	if e != nil || len(public) != ed25519.PublicKeySize {
		return result, ErrUnauthorized
	}
	if result.CenterType != token.CenterType || result.NetworkMode != token.NetworkMode ||
		!fleetprotocol.ValidCenterNetworkMode(result.CenterType, result.NetworkMode) {
		return result, ErrFleetCenterType
	}
	if token.CenterType == "cloud" {
		if result.ManagementTransport != "" && (!negotiate || !cloudOutboundAllowed(result.ManagementTransport, result.Channels.External) || result.BusinessEndpoint != origin || result.CenterTLSFingerprint != "") {
			return result, ErrUnauthorized
		}
	}
	if negotiate {
		if !s.acceptsManagement(result.ManagementTransport) || len(selected) > 0 && selected[0].ManagementTransport != result.ManagementTransport {
			return result, ErrUnauthorized
		}
		if result.ManagementTransport != "" && action != "network" {
			plan := result.Channels
			if !enterpriseFleet.acceptsPlan(s.cfg, plan) || plan.Management != result.ManagementTransport ||
				proof.DataTransport != "" && proof.DataTransport != "auto" && plan.Data != proof.DataTransport ||
				action == "prepare" && !fleetlink.CheckChallenge(proof, result.CenterID, plan, result.Challenge, public) ||
				len(selected) > 0 && plan != selected[0].Channels {
				return result, ErrUnauthorized
			}
		} else if result.Channels != (fleetlink.Plan{}) {
			return result, ErrUnauthorized
		}
		current, e := s.storageConnection()
		same := e == nil && current.CenterID == result.CenterID && current.NodeID == token.NodeID
		if same && current.ManagementTransport != "" && current.ManagementTransport != result.ManagementTransport {
			return result, ErrUnauthorized
		}
		if action == "prepare" && result.ManagementTransport == "" && !same && !s.legacyEnrollmentAllowed() {
			return result, ErrUnauthorized
		}
	}
	if token.FleetBootstrapURL != "" {
		if len(result.CenterTLSFingerprint) != 64 || strings.Trim(result.CenterTLSFingerprint, "0123456789abcdef") != "" {
			return result, ErrUnauthorized
		}
		if token.UsesEnterpriseOverlay() {
			endpoint, e := url.Parse(result.BusinessEndpoint)
			if e != nil || endpoint.Scheme != "https" || !isFleetOverlayAddress(endpoint.Host) ||
				validateFleetEnrollmentEndpoint(result.BusinessEndpoint) != nil || !validHeadscaleOrigin(result.LoginServer) {
				return result, ErrUnauthorized
			}
		} else if result.BusinessEndpoint != origin {
			return result, ErrUnauthorized
		}
	}
	if action != "network" {
		result.NetworkAuthKey = ""
	}
	result.CenterURL = origin
	return result, nil
}
func (s *Service) requestConnectionSwitch(ctx context.Context, raw string) (*fleetprotocol.AgentStatus, error) {
	return s.requestConnectionSwitchScoped(ctx, raw, nil)
}

func (s *Service) requestConnectionSwitchScoped(ctx context.Context, raw string, scope *OnboardScope) (*fleetprotocol.AgentStatus, error) {
	return s.requestConnectionSwitchWithMode(ctx, raw, scope, "")
}

func (s *Service) requestConnectionSwitchWithMode(ctx context.Context, raw string, scope *OnboardScope, desktopClaimID string, workspace ...*DesktopWorkspace) (*fleetprotocol.AgentStatus, error) {
	token, err := fleetprotocol.ParseConnectionToken(raw)
	if err != nil {
		return nil, ErrInvalid
	}
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	if desktopClaimID != "" {
		connected, err := s.nativeDesktopConnectedLocked(ctx)
		if err != nil {
			return nil, err
		}
		if connected {
			return nil, repo.ErrConflict
		}
	}
	if scope != nil {
		if err := s.checkOnboardBinding(*scope); err != nil {
			return nil, err
		}
	}
	// Candidate validation precedes *every* local side effect, including Agent
	// configuration. TLS failure and an invalid token leave the current link intact.
	prepared, err := s.bootstrapConnection(ctx, token, "prepare", "")
	// Desktop consent can retry the read-only prepare step after a transient
	// transport failure. Each request uses a fresh signed proof.
	if desktopClaimID != "" && scope == nil && errors.Is(err, ErrFleetPeerUnavailable) && ctx.Err() == nil {
		prepared, err = s.bootstrapConnection(ctx, token, "prepare", "")
	}
	if err != nil {
		if scope != nil {
			var peer *fleetPeerError
			if errors.As(err, &peer) && (peer.Status == http.StatusUnauthorized || peer.Status == http.StatusForbidden) {
				return nil, ErrUnauthorized
			}
			return nil, errors.Join(ErrFleetPeerUnavailable, err)
		}
		return nil, err
	}
	if scope != nil {
		// The authenticated center checks BasicAuth, ClientID and NodeID together.
		// Only after prepare may metadata be accepted as the requested scope.
		if prepared.CenterURL != scope.CloudOrigin || prepared.NodeID != scope.NodeID || prepared.CenterType != "cloud" {
			return nil, ErrOnboardScope
		}
		if previous, e := s.loadConnectionSwitch(); e == nil && previous.NodeID == scope.NodeID && previous.CenterURL == scope.CloudOrigin && previous.State != "cancelled" {
			if previous.OnboardScope == nil {
				previous.OnboardScope = scope
				if err := writeFleetState(s.cfg.IdentityDir, "connection-switch.json", previous); err != nil {
					return nil, err
				}
			}
			return &fleetprotocol.AgentStatus{CenterURL: previous.CenterURL, FleetNodeID: previous.NodeID, ConnectionState: "connecting"}, nil
		}
	}
	status, err := s.localAgent.Status(ctx)
	if err != nil {
		return nil, err
	}
	if status == nil {
		return nil, ErrFleetAgentUnavailable
	}
	if active, e := s.storageConnection(); e == nil && active.CenterID == prepared.CenterID && active.NodeID != token.NodeID {
		if scope != nil || prepared.CenterType != "cloud" {
			return nil, repo.ErrConflict
		}
		if err := s.checkCloudNodeReplacement(ctx, active.NodeID, prepared, status); err != nil {
			return nil, err
		}
	}
	job := fleetConnectionSwitch{Channels: prepared.Channels, ManagementTransport: prepared.ManagementTransport, Challenge: prepared.Challenge, ChallengeAt: time.Now().UnixMilli(), OnboardScope: scope, DesktopClaimID: desktopClaimID, NetworkMode: prepared.NetworkMode, Token: raw, CenterURL: prepared.CenterURL, NodeID: token.NodeID, CenterID: prepared.CenterID, CenterPublicKey: prepared.CenterPublicKey, State: "network", UpdatedAt: time.Now().UnixMilli()}
	if len(workspace) > 0 {
		job.DesktopWorkspace = workspace[0]
	}
	if err = writeFleetState(s.cfg.IdentityDir, "connection-switch.json", job); err != nil {
		return nil, err
	}
	// This response acknowledges a durable request; current/get reports completion.
	copy := *status
	copy.CenterURL = job.CenterURL
	copy.FleetNodeID = job.NodeID
	copy.ConnectionState = "connecting"
	return &copy, nil
}

func (s *Service) checkCloudNodeReplacement(ctx context.Context, oldNodeID string, next fleetCenterRegistration, status *fleetprotocol.AgentStatus) error {
	var previous fleetCenterRegistration
	raw, err := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json"))
	if err != nil {
		return err
	}
	if json.Unmarshal(raw, &previous) != nil || previous.NodeID != oldNodeID ||
		previous.CenterID != next.CenterID || previous.CenterPublicKey != next.CenterPublicKey {
		return repo.ErrConflict
	}
	// 管理员可在旧连接断开后手动提交新凭据，即使中心尚保留旧节点记录。
	if status.FleetNodeID == oldNodeID && status.ConnectionState == fleetprotocol.ConnectionDisconnected {
		return nil
	}
	// 新身份可能已交给 Agent，而注册仍在重试。相同请求可以继续。
	if job, err := s.loadConnectionSwitch(); err == nil && job.Token != "" &&
		job.NodeID == next.NodeID && job.CenterID == next.CenterID &&
		job.CenterPublicKey == next.CenterPublicKey && status.FleetNodeID == next.NodeID {
		return nil
	}
	// 使用新 Token 已验证的中心地址，避免旧域名重定向被当作撤销。
	_, _, err = s.exchangeFleetPeerToken(ctx, next.CenterURL, oldNodeID, "storage.definition", "node", "", 0, false)
	var peer *fleetPeerError
	if errors.As(err, &peer) && peer.Status == http.StatusUnauthorized && peer.Code == "FLEET_UNAUTHORIZED" {
		return nil
	}
	if err != nil {
		return err
	}
	return repo.ErrConflict
}

func (s *Service) reconcileConnectionSwitch(ctx context.Context) {
	if license.Default().IsHost() || s.localAgent == nil {
		return
	}
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	job, err := s.loadConnectionSwitch()
	if err != nil || job.State == "ready" || job.Token == "" {
		return
	}
	s.reconcileConnectionSwitchLocked(ctx, job)
}

func (s *Service) reconcileConnectionSwitchLocked(ctx context.Context, job fleetConnectionSwitch) {
	err := s.advanceConnectionSwitch(ctx, &job)
	if errors.Is(err, errWaitingForManagement) && time.Since(time.UnixMilli(job.UpdatedAt)) < 10*time.Second {
		return
	}
	job.UpdatedAt = time.Now().UnixMilli()
	job.CauseCode = ""
	if err != nil {
		job.ErrorCode = "CENTER_SWITCH_" + strings.ToUpper(job.State) + "_FAILED"
		var agentErr *FleetAgentResponseError
		var peerErr *fleetPeerError
		if errors.Is(err, errWaitingForManagement) {
			job.CauseCode = "FLEET_MANAGEMENT_OFFLINE"
		} else if errors.As(err, &agentErr) {
			job.CauseCode = fleetprotocol.ConnectionDiagnosticCode(agentErr.Code)
		} else if errors.Is(err, fleetlink.ErrEndpointNotFound) || errors.As(err, &peerErr) && peerErr.Status == http.StatusNotFound {
			job.CauseCode = "FLEET_CENTER_ENDPOINT_NOT_FOUND"
		} else if errors.As(err, &peerErr) && peerErr.Status == http.StatusUnauthorized && peerErr.Code == "FLEET_UNAUTHORIZED" {
			job.CauseCode = "FLEET_AUTH_REVOKED"
		} else if peerErr != nil && peerErr.Status >= http.StatusInternalServerError {
			job.CauseCode = "FLEET_CLOUD_UNAVAILABLE"
		} else if errors.Is(err, ErrFleetAgentUnavailable) || errors.Is(err, ErrFleetAgentNotConfigured) {
			job.CauseCode = "FLEET_AGENT_UNAVAILABLE"
		}
	} else {
		job.ErrorCode = ""
	}
	if job.State == "ready" {
		job.Token = ""
	}
	_ = writeFleetState(s.cfg.IdentityDir, "connection-switch.json", job)
}
func (s *Service) advanceConnectionSwitch(ctx context.Context, job *fleetConnectionSwitch) error {
	token, err := fleetprotocol.ParseConnectionToken(job.Token)
	if err != nil {
		return err
	}
	if token.UsesEnterpriseOverlay() {
		s.overlay.mu.Lock()
		running := s.overlay.server != nil
		s.overlay.mu.Unlock()
		if job.State == "network" || !running {
			prepared, e := s.bootstrapConnection(ctx, token, "prepare", "")
			if e != nil {
				return e
			}
			if prepared.CenterID != job.CenterID || prepared.CenterPublicKey != job.CenterPublicKey {
				return ErrUnauthorized
			}
			_, err = s.joinFleetOverlay(ctx, prepared.LoginServer, job.NodeID, fleetEdgeTag,
				func(ctx context.Context) (string, error) {
					enrollment, err := s.bootstrapConnection(ctx, token, "network", "")
					if err != nil {
						return "", err
					}
					if enrollment.CenterID != job.CenterID || enrollment.CenterPublicKey != job.CenterPublicKey ||
						enrollment.LoginServer != prepared.LoginServer || enrollment.NetworkAuthKey == "" {
						return "", ErrUnauthorized
					}
					return enrollment.NetworkAuthKey, nil
				})
			if err != nil {
				return err
			}
		}
	}
	if job.State == "network" {
		agentToken := job.Token
		if job.ManagementTransport != "" && token.CenterType == "enterprise" {
			agentToken, err = token.BackendManagedToken()
			if err != nil {
				return err
			}
		}
		if _, err = s.localAgent.ConfigureConnection(ctx, agentToken); err != nil {
			return err
		}
		job.State = "registration"
		job.ErrorCode, job.CauseCode = "", ""
		job.UpdatedAt = time.Now().UnixMilli()
		if err = writeFleetState(s.cfg.IdentityDir, "connection-switch.json", job); err != nil {
			return err
		}
	}
	networkID := ""
	if token.NetworkMode == fleetprotocol.NetworkModeTailscale && !token.UsesEnterpriseOverlay() {
		agent, ok := s.localAgent.(localFleetNetwork)
		if !ok {
			return ErrFleetAgentUnavailable
		}
		network, e := agent.NetworkStatus(ctx)
		if e != nil || network.State != "online" || network.NodeID == "" {
			return ErrFleetPeerUnavailable
		}
		networkID = network.NodeID
	}
	if job.State == "registration" {
		if job.ManagementTransport != "" && time.Since(time.UnixMilli(job.ChallengeAt)) > 45*time.Second {
			next, e := s.bootstrapConnection(ctx, token, "prepare", "")
			if e != nil {
				return e
			}
			if next.CenterID != job.CenterID || next.CenterPublicKey != job.CenterPublicKey || next.ManagementTransport != job.ManagementTransport || next.Channels != job.Channels {
				return ErrUnauthorized
			}
			job.Challenge, job.ChallengeAt = next.Challenge, time.Now().UnixMilli()
		}
		registration, e := s.bootstrapConnection(ctx, token, "register", networkID, job)
		if e != nil {
			return e
		}
		if registration.CenterID != job.CenterID || registration.CenterPublicKey != job.CenterPublicKey {
			return ErrUnauthorized
		}
		registration.Challenge = ""
		if e = s.commitCenterConnection(ctx, registration); e != nil {
			return e
		}
		job.Challenge, job.ChallengeAt = "", 0
		job.State = "verification"
		job.ErrorCode, job.CauseCode = "", ""
		job.UpdatedAt = time.Now().UnixMilli()
		if e = writeFleetState(s.cfg.IdentityDir, "connection-switch.json", job); e != nil {
			return e
		}
	}
	connection, err := s.storageConnection()
	if err != nil {
		return err
	}
	// Data exchange is independent. The capability probe uses the selected
	// session, which starts in verification before ready-only heartbeats.
	if connection.ManagementTransport != "" {
		if err := s.managementCheck(connection); err != nil {
			return err
		}
	}
	if err = s.syncStorageDefinitions(ctx, true); err != nil {
		return err
	}
	if err = s.probeStorageTransport(ctx, connection); err != nil {
		return err
	}
	verified, err := s.bootstrapConnection(ctx, token, "verify", networkID, job)
	if err != nil {
		return err
	}
	if job.ManagementTransport != "" && verified.RegisteredAt != connection.RegisteredAt {
		return ErrUnauthorized
	}
	if (token.FleetBootstrapURL != "" || job.ManagementTransport != "") && (verified.CenterID != job.CenterID ||
		verified.CenterPublicKey != job.CenterPublicKey || verified.CenterTLSFingerprint != connection.CenterTLSFingerprint ||
		verified.BusinessEndpoint != connection.endpoint() || verified.LoginServer != connection.LoginServer) {
		return ErrUnauthorized
	}
	// A verified reconnection is new reachability evidence. Resume that center's
	// retained deliveries without waiting out the previous offline backoff. The
	// normal worker still owns ordering, leases, retries and committed receipts.
	if err = repo.ResumeCollectionStorageDelivery(repo.GetUnsConn(ctx), job.CenterID); err != nil {
		return err
	}
	s.storageSignals().wake("startup")
	if !token.UsesEnterpriseOverlay() {
		s.overlay.close()
	}
	job.State = "ready"
	return nil
}
func (s *Service) commitCenterConnection(ctx context.Context, next fleetCenterRegistration) error {
	var previous fleetCenterRegistration
	raw, err := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json"))
	if err == nil {
		if json.Unmarshal(raw, &previous) != nil || previous.CenterID == "" {
			return ErrInvalid
		}
		if previous.CenterID != next.CenterID || previous.NodeID != next.NodeID {
			name := "connection-archive-" + digest([]byte(previous.CenterID+"/"+previous.NodeID)) + ".json"
			if err = writeFleetState(s.cfg.IdentityDir, name, previous); err != nil {
				return err
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Commit the DB fence first. If the process stops before the file rename,
	// remote writes require the new mapping and queries fail on the identity
	// mismatch, rather than silently delivering new writes to the old center.
	err = repo.GetUnsConn(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(814206108)").Error; err != nil {
			return err
		}
		p, err := repo.GlobalStorage(tx)
		if err != nil {
			return err
		}
		replacingNode := previous.CenterID == next.CenterID && previous.NodeID != next.NodeID
		if replacingNode {
			// 同中心换绑也需要重新同步目标。队列里的投递仍保留原目标。
			if err := tx.Where("center_id = ?", next.CenterID).Delete(&repo.StorageCollectionMapping{}).Error; err != nil {
				return err
			}
		}
		if p.CenterID != next.CenterID || replacingNode {
			p.CenterID = next.CenterID
			p.Revision++
			p.UpdatedAt = time.Now().UnixMilli()
			p.Mode = "both"
			return repo.SaveGlobalStorage(tx, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return writeFleetState(s.cfg.IdentityDir, "connection.json", next)
}

// Resolve only a locally retained, exact target. Never send old events through
// the new center or accept archived center credentials for inbound requests.
func (s *Service) deliveryConnection(centerID, targetCollectionID, sourceCollectionID string) (storageConnection, error) {
	if license.Default().IsHost() {
		return storageConnection{}, ErrHostCannotConnect
	}
	current, err := s.storageConnection()
	if err == nil && current.CenterID == centerID && storageMetadataID(current.NodeID, sourceCollectionID) == targetCollectionID {
		return current, nil
	}
	entries, err := os.ReadDir(s.cfg.IdentityDir)
	if err != nil {
		return storageConnection{}, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "connection-archive-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, e := os.ReadFile(filepath.Join(s.cfg.IdentityDir, entry.Name()))
		if e != nil {
			return storageConnection{}, e
		}
		var old storageConnection
		if json.Unmarshal(raw, &old) == nil && old.CenterID == centerID && storageMetadataID(old.NodeID, sourceCollectionID) == targetCollectionID {
			return old, nil
		}
	}
	return storageConnection{}, errors.New("ORIGINAL_CENTER_UNAVAILABLE")
}
