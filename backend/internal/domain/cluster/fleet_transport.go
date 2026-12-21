package cluster

import (
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsv2"
	"backend/internal/fleetprotocol"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"

	"backend/internal/runtimeenv"
	"errors"
	"fmt"
	"golang.org/x/net/proxy"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"backend/internal/domain/license"
	"backend/internal/fleetlink"
	"backend/internal/repo"
	"backend/internal/unsref"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Transport identities never become a user Session or an administrator Subject.
// Every handler additionally checks its exact operation and target resource.
var ErrFleetPeerUnavailable = errors.New("Fleet peer connection unavailable")
var ErrFleetAuthorizationRevoked = errors.New("Fleet task authorization explicitly revoked")
var ErrFleetInstallationChanged = errors.New("Fleet target installation changed")
var ErrFleetDefinitionPending = errors.New("Fleet Collection definition pending")

type fleetExpectedInstallationKey struct{}

// WithFleetExpectedInstallation binds a queued operation to the Edge identity
// captured by its preview. The transport checks it after loading the current
// registration and before signing or sending a request.
func WithFleetExpectedInstallation(ctx context.Context, installationID string) context.Context {
	return context.WithValue(ctx, fleetExpectedInstallationKey{}, installationID)
}

func fleetCenterScope(scope string) bool {
	return scope == "storage.definition" || scope == "storage.target" || scope == "alarms.ingest" || scope == FleetHeartbeatScope
}

type cachedFleetToken struct {
	Token     string
	ExpiresAt int64
}

type FleetServiceClaims = fleetprotocol.ServiceClaims
type FleetExchangeProof = fleetlink.ExchangeProof
type FleetExchangeRequest = fleetlink.ExchangeRequest
type fleetServiceGrant struct {
	GrantID    string `gorm:"primaryKey"`
	NodeID     string
	Scope      string
	ResourceID string
	Revision   int64
	Enabled    bool
	CreatedBy  int64
	CreatedAt  int64
}

func (fleetServiceGrant) TableName() string { return "fleet_service_grant" }

func (s *Service) signFleetToken(claims FleetServiceClaims) (string, error) {
	identity, err := s.fleetIdentity()
	if err != nil {
		return "", err
	}
	rawKey, _ := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	key := ed25519.PrivateKey(rawKey)
	header, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": digest(key.Public().(ed25519.PublicKey))})
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	return signed + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(signed))), nil
}
func verifyFleetToken(token, public string) (FleetServiceClaims, error) {
	claims, err := fleetprotocol.VerifyServiceToken(token, public)
	if err != nil {
		return claims, ErrUnauthorized
	}
	return claims, nil
}
func (s *Service) ExchangeFleetToken(ctx context.Context, req FleetExchangeRequest) (any, error) {
	if !s.CollaborationEnabled() || !license.Default().IsHost() {
		return nil, ErrUnauthorized
	}
	p := req.Proof
	now := time.Now().UnixMilli()
	if p.Timestamp < now-60000 || p.Timestamp > now+30000 || len(p.Nonce) < 16 || len(p.Nonce) > 128 || (!fleetCenterScope(p.Scope) && p.Scope != fleetlink.SessionScope) || p.ResourceID == "" {
		return nil, ErrUnauthorized
	}
	node, err := s.fleetRepo.CollaborationNode(ctx, p.NodeID)
	if err != nil || node.RegistrationStatus != "registered" {
		return nil, ErrUnauthorized
	}
	public, err := base64.RawURLEncoding.DecodeString(node.PublicKey)
	if err != nil || len(public) != ed25519.PublicKeySize {
		return nil, ErrUnauthorized
	}
	sig, err := base64.RawURLEncoding.DecodeString(req.Signature)
	// Method and endpoint are fixed by the signed domain, all body fields covered.
	if err != nil || !ed25519.Verify(public, p.SigningBytes(), sig) {
		return nil, ErrUnauthorized
	}
	if p.Scope == fleetlink.SessionScope {
		if p.ConsumerID != "" || p.ResourceID != node.ManagementTransport || p.InstallationID != node.InstallationID || p.CenterID == "" {
			return nil, ErrUnauthorized
		}
		b := managementBinding(p.CenterID, node.FleetCollaborationNode)
		if !s.validManagement(ctx, b) {
			return nil, ErrUnauthorized
		}
		err = repo.GetCommonConn(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("DELETE FROM fleet_proof_nonce WHERE expires_at < ?", now).Error; err != nil {
				return err
			}
			return tx.Exec("INSERT INTO fleet_proof_nonce(node_id,nonce,expires_at) VALUES (?,?,?)", p.NodeID, p.Nonce, now+120000).Error
		})
		if err != nil {
			return nil, ErrUnauthorized
		}
		plan, err := s.channelPlan(b.Mode, "")
		if err != nil {
			return nil, err
		}
		return s.management.hub.IssuePlan(b, plan)
	}
	if p.Scope == "storage.definition" {
		if p.ResourceID != "node" || p.ConsumerID != "" {
			return nil, ErrUnauthorized
		}
		base := fleetServiceGrant{GrantID: storageGrant(p.NodeID, "definition"), NodeID: p.NodeID, Scope: p.Scope, ResourceID: "node", Revision: 1, Enabled: true, CreatedAt: now}
		if err := repo.GetCommonConn(ctx).Where("grant_id=?", base.GrantID).FirstOrCreate(&base).Error; err != nil {
			return nil, err
		}
	}
	if p.Scope == "alarms.ingest" {
		if p.ResourceID != "node" || p.ConsumerID != "" || node.InstallationID == "" {
			return nil, ErrUnauthorized
		}
		base := fleetServiceGrant{GrantID: alarmIngressGrant(p.NodeID, node.InstallationID), NodeID: p.NodeID,
			Scope: p.Scope, ResourceID: "node", Revision: 1, Enabled: true, CreatedAt: now}
		if err := repo.GetCommonConn(ctx).Where("grant_id=?", base.GrantID).FirstOrCreate(&base).Error; err != nil {
			return nil, err
		}
		p.ConsumerID = base.GrantID
	}
	if p.Scope == FleetHeartbeatScope {
		if node.ManagementTransport != "" || !s.legacyCallbackAllowed() {
			return nil, ErrUnauthorized
		}
		if p.ResourceID != "node" || p.ConsumerID != "" || node.InstallationID == "" {
			return nil, ErrUnauthorized
		}
		base := fleetServiceGrant{GrantID: fleetHeartbeatGrant(p.NodeID, node.InstallationID), NodeID: p.NodeID,
			Scope: p.Scope, ResourceID: "node", Revision: 1, Enabled: true, CreatedAt: now}
		if err := repo.GetCommonConn(ctx).Where("grant_id=?", base.GrantID).FirstOrCreate(&base).Error; err != nil {
			return nil, err
		}
		p.ConsumerID = base.GrantID
	}
	var grant fleetServiceGrant
	streamOutput := p.Scope == "storage.target" && p.ConsumerID == StreamOutputConsumerID
	err = repo.GetCommonConn(ctx).Transaction(func(tx *gorm.DB) error {
		if streamOutput {
			if !unsref.ValidMetadataID(p.ResourceID) {
				return ErrUnauthorized
			}
			current, err := s.lockStreamOutputNode(ctx, tx, p.NodeID, node.InstallationID)
			if err != nil {
				return err
			}
			if current.PublicKey != node.PublicKey {
				return ErrUnauthorized
			}
			grant = fleetServiceGrant{GrantID: StreamOutputConsumerID}
		} else {
			query := tx.Where("node_id=? AND scope=? AND resource_id=? AND enabled=true", p.NodeID, p.Scope, p.ResourceID)
			if p.ConsumerID != "" {
				query = query.Where("grant_id=?", p.ConsumerID)
			} else {
				var count int64
				if err := query.Model(&fleetServiceGrant{}).Count(&count).Error; err != nil || count < 1 || count != 1 {
					return ErrUnauthorized
				}
			}
			if err := query.Take(&grant).Error; err != nil {
				// The installation proof was verified above. A known disabled ingress
				// grant is terminal; missing grants and token expiry remain distinct.
				if errors.Is(err, gorm.ErrRecordNotFound) && p.Scope == "ingress.batch" && p.ConsumerID != "" {
					var revoked int64
					if e := tx.Model(&fleetServiceGrant{}).Where("grant_id=? AND node_id=? AND scope=? AND resource_id=? AND enabled=false", p.ConsumerID, p.NodeID, p.Scope, p.ResourceID).Count(&revoked).Error; e != nil {
						return e
					} else if revoked == 1 {
						return ErrFleetAuthorizationRevoked
					}
				}
				return err
			}
		}
		if err := tx.Exec("DELETE FROM fleet_proof_nonce WHERE expires_at < ?", now).Error; err != nil {
			return err
		}
		return tx.Exec("INSERT INTO fleet_proof_nonce(node_id,nonce,expires_at) VALUES (?,?,?)", p.NodeID, p.Nonce, now+120000).Error
	})
	if err != nil {
		if errors.Is(err, ErrFleetAuthorizationRevoked) {
			return nil, err
		}
		return nil, ErrUnauthorized
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	if err != nil {
		return nil, err
	}
	claims := FleetServiceClaims{Issuer: identity.InstallationID, Audience: identity.InstallationID, Subject: p.NodeID, Scope: p.Scope, ResourceID: p.ResourceID, GrantID: grant.GrantID, GrantRevision: grant.Revision, IssuedAt: time.Now().Unix(), ExpiresAt: time.Now().Unix() + 90, TokenID: uuid.NewString()}
	if dataPath(p.Scope) != "" {
		claims.InstallationID = node.InstallationID
		claims.RegisteredAt = node.RegisteredAt
	}
	token, err := s.signFleetToken(claims)
	if err != nil {
		return nil, err
	}
	return map[string]any{"token": token, "expiresAt": claims.ExpiresAt * 1000}, nil
}

// The upgrade has no target of its own. Authorize the actual storage grant
// in the signed token, then require the exact scope and resource on every
// operation. HTTPS and WSS share the same live grant checks.
func (s *Service) verifyStorageToken(ctx context.Context, token, scope, resource string) (FleetServiceClaims, error) {
	if !license.Default().IsHost() || !s.CollaborationEnabled() {
		return FleetServiceClaims{}, ErrUnauthorized
	}
	s.mu.Lock()
	identity, err := s.fleetIdentity()
	s.mu.Unlock()
	if err != nil {
		return FleetServiceClaims{}, err
	}
	rawKey, _ := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	public := base64.RawURLEncoding.EncodeToString(ed25519.PrivateKey(rawKey).Public().(ed25519.PublicKey))
	claims, err := verifyFleetToken(token, public)
	if err != nil || claims.Issuer != identity.InstallationID || claims.Audience != identity.InstallationID || claims.InstallationID == "" ||
		dataPath(claims.Scope) == "" || scope != "" && (claims.Scope != scope || claims.ResourceID != resource) {
		return claims, ErrUnauthorized
	}
	if binding, ok := ctx.Value(dataBindingKey{}).(dataBinding); ok && !binding.matches(claims) {
		return claims, ErrUnauthorized
	}
	if claims.GrantID == StreamOutputConsumerID {
		node, nodeErr := s.fleetRepo.CollaborationNode(ctx, claims.Subject)
		if nodeErr != nil || node.RegistrationStatus != "registered" {
			return claims, ErrUnauthorized
		}
		if claims.Scope != "storage.target" || claims.GrantRevision != 0 || !unsref.ValidMetadataID(claims.ResourceID) ||
			claims.InstallationID != node.InstallationID || claims.RegisteredAt != node.RegisteredAt {
			return claims, &StreamOutputError{Status: 403, Code: "STREAM_OUTPUT_NODE_DENIED"}
		}
		return claims, nil
	}
	allowed, err := s.fleetRepo.FleetStorageGrantAllowed(ctx, claims.Subject, claims.GrantID, claims.Scope, claims.ResourceID, claims.GrantRevision, claims.InstallationID, claims.RegisteredAt)
	if err != nil {
		return claims, err
	}
	if !allowed {
		return claims, ErrUnauthorized
	}
	return claims, nil
}

// VerifyFleetServiceToken pins the center identity persisted during TLS enrollment.
// The receiving center also rechecks the live grant for immediate revocation.
func (s *Service) VerifyFleetServiceToken(ctx context.Context, token, scope, resource string) (FleetServiceClaims, error) {
	if dataPath(scope) != "" {
		return s.verifyStorageToken(ctx, token, scope, resource)
	}
	if ctx.Value(dataBindingKey{}) != nil {
		return FleetServiceClaims{}, ErrUnauthorized
	}
	// Centers accept Edge uploads, but cannot be managed as another center's Edge.
	// Recheck the current role even when a previous connection/key is still saved.
	if !fleetCenterScope(scope) && license.Default().IsHost() {
		return FleetServiceClaims{}, ErrHostCannotConnect
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	if err != nil {
		return FleetServiceClaims{}, err
	}
	rawKey, _ := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	public := base64.RawURLEncoding.EncodeToString(ed25519.PrivateKey(rawKey).Public().(ed25519.PublicKey))
	issuer := identity.InstallationID
	if !fleetCenterScope(scope) {
		raw, err := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json"))
		if err != nil {
			return FleetServiceClaims{}, ErrUnauthorized
		}
		var connection struct {
			ManagementTransport string `json:"managementTransport"`
			NodeID              string `json:"nodeId"`
			CenterID            string `json:"centerId"`
			CenterPublicKey     string `json:"centerPublicKey"`
		}
		if json.Unmarshal(raw, &connection) != nil || connection.CenterID == "" {
			return FleetServiceClaims{}, ErrUnauthorized
		}
		if connection.ManagementTransport != "" {
			b, ok := ctx.Value(managementContextKey{}).(fleetlink.Binding)
			if !ok || b.Mode != connection.ManagementTransport || b.Center != connection.CenterID || b.Node != connection.NodeID || b.Installation != identity.InstallationID {
				return FleetServiceClaims{}, ErrUnauthorized
			}
		} else if !s.legacyCallbackAllowed() {
			return FleetServiceClaims{}, ErrUnauthorized
		}
		issuer, public = connection.CenterID, connection.CenterPublicKey
	}
	claims, err := verifyFleetToken(token, public)
	if err != nil || claims.Issuer != issuer || claims.Audience != identity.InstallationID || claims.Scope != scope || claims.ResourceID != resource {
		return claims, ErrUnauthorized
	}
	if fleetCenterScope(scope) {
		if !license.Default().IsHost() {
			return claims, ErrUnauthorized
		}
		node, nodeErr := s.fleetRepo.CollaborationNode(ctx, claims.Subject)
		if nodeErr != nil || node.RegistrationStatus != "registered" {
			return claims, ErrUnauthorized
		}
		if scope == "alarms.ingest" && (resource != "node" || node.InstallationID == "" || claims.GrantID != alarmIngressGrant(claims.Subject, node.InstallationID)) {
			return claims, ErrUnauthorized
		}
		if scope == FleetHeartbeatScope && (resource != "node" || node.InstallationID == "" || claims.GrantID != fleetHeartbeatGrant(claims.Subject, node.InstallationID)) {
			return claims, ErrUnauthorized
		}
		var count int64
		query := repo.GetCommonConn(ctx).Model(&fleetServiceGrant{}).Where("grant_id=? AND node_id=? AND revision=? AND enabled=true", claims.GrantID, claims.Subject, claims.GrantRevision)
		query = query.Where("scope=? AND resource_id=?", scope, resource)
		err := query.Count(&count).Error
		if err != nil {
			return claims, err
		}
		if count != 1 {
			if scope == "ingress.batch" {
				var revoked int64
				if e := repo.GetCommonConn(ctx).Model(&fleetServiceGrant{}).Where("grant_id=? AND node_id=? AND scope=? AND resource_id=? AND enabled=false", claims.GrantID, claims.Subject, scope, resource).Count(&revoked).Error; e != nil {
					return claims, e
				} else if revoked == 1 {
					return claims, ErrFleetAuthorizationRevoked
				}
			}
			return claims, ErrUnauthorized
		}
	} else if claims.Subject != "center:"+issuer {
		return claims, ErrUnauthorized
	}
	return claims, nil
}

// CallFleetNode only accepts a persisted node and a fixed operation allowlist.
// No caller-provided URL, Cookie, API key or arbitrary forwarding endpoint.
func (s *Service) CallFleetNode(ctx context.Context, nodeID, scope, resource string, payload any) (json.RawMessage, error) {
	return s.callFleetNode(ctx, nodeID, scope, resource, payload, false)
}
func (s *Service) callFleetNode(ctx context.Context, nodeID, scope, resource string, payload any, receiptOnly bool) (json.RawMessage, error) {
	path, ok := fleetNodePath(scope)
	if !ok || !license.Default().IsHost() {
		return nil, ErrUnauthorized
	}
	node, err := s.fleetRepo.CollaborationNode(ctx, nodeID)
	if err != nil || node.RegistrationStatus != "registered" || node.InstallationID == "" {
		return nil, ErrUnauthorized
	}
	if expected, bound := ctx.Value(fleetExpectedInstallationKey{}).(string); bound && expected != node.InstallationID {
		return nil, ErrFleetInstallationChanged
	}
	centerID, err := s.installationID()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	id := uuid.NewString()
	claims := FleetServiceClaims{Issuer: centerID, Audience: node.InstallationID, Subject: "center:" + centerID, Scope: scope, ResourceID: resource, IssuedAt: now, ExpiresAt: now + 90, TokenID: id}
	body, err := json.Marshal(map[string]any{"resourceId": resource, "payload": payload})
	if err != nil {
		return nil, err
	}
	if node.ManagementTransport != "" {
		return s.callManagement(ctx, managementBinding(centerID, node.FleetCollaborationNode), claims, fleetlink.Request{Scope: scope, Resource: resource, Body: body, ReceiptOnly: receiptOnly})
	}
	if receiptOnly {
		return nil, ErrUnauthorized
	}
	s.mu.Lock()
	token, err := s.signFleetToken(claims)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !s.legacyCallbackAllowed() {
		return nil, ErrUnauthorized
	}
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: node.Endpoint, pin: node.TLSFingerprint})
	return s.fleetHTTP(ctx, node.Endpoint+"/api/node/v1/fleet/execution"+path, token, body)
}
func (s *Service) fleetHTTP(ctx context.Context, endpoint, token string, body []byte) (json.RawMessage, error) {
	return s.fleetHTTPHeaders(ctx, endpoint, token, body, nil)
}

// Control transport preserves the canonical business body and the fixed
// deployment/expiry headers. Only registered targets and exact actions exist.
func (s *Service) CallFleetControl(ctx context.Context, nodeID, code, action, grantID string, revision int64, body any, headers map[string]string) (json.RawMessage, error) {
	return s.callFleetControl(ctx, nodeID, code, action, grantID, revision, body, headers, false)
}

func (s *Service) callFleetControl(ctx context.Context, nodeID, code, action, grantID string, revision int64, body any, headers map[string]string, automatic bool) (json.RawMessage, error) {
	paths := map[string]string{"discover": "/controls/discover", "describe": "/controls/" + code + "/describe", "invoke": "/controls/" + code + "/invoke", "get": "/controls/" + code + "/invocations/get"}
	path, ok := paths[action]
	if !ok || !s.CollaborationEnabled() || !license.Default().IsHost() || !unsref.ValidMetadataID(code) || action == "discover" && code != "node" {
		return nil, ErrUnauthorized
	}
	for key := range headers {
		if action != "invoke" || key != "Idempotency-Key" && key != "X-Control-Capability-Version" && key != "X-Control-Expires-At" {
			return nil, ErrInvalid
		}
	}
	if action == "invoke" {
		if err := s.requireRemoteControl(ctx, nodeID); err != nil {
			return nil, err
		}
	}
	node, err := s.fleetRepo.CollaborationNode(ctx, nodeID)
	if err != nil || node.RegistrationStatus != "registered" || node.InstallationID == "" {
		return nil, ErrUnauthorized
	}
	centerID, err := s.installationID()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	id := uuid.NewString()
	claims := FleetServiceClaims{Issuer: centerID, Automatic: automatic, Audience: node.InstallationID, Subject: "center:" + centerID, Scope: "controls." + action, ResourceID: code, GrantID: grantID, GrantRevision: revision, IssuedAt: now, ExpiresAt: now + 90, TokenID: id}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if node.ManagementTransport != "" {
		return s.callManagement(ctx, managementBinding(centerID, node.FleetCollaborationNode), claims, fleetlink.Request{Scope: "controls." + action, Resource: code, Body: raw, Headers: headers})
	}
	s.mu.Lock()
	token, err := s.signFleetToken(claims)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !s.legacyCallbackAllowed() {
		return nil, ErrUnauthorized
	}
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: node.Endpoint, pin: node.TLSFingerprint})
	return s.fleetHTTPHeaders(ctx, node.Endpoint+"/openapi/v1"+path, token, raw, headers)
}

func (s *Service) newFleetTransport(ctx context.Context, endpoint string) (*http.Transport, [32]byte, error) {
	var caHash [32]byte
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, caHash, err
	}
	if s.cfg.TLSCAFile != "" {
		pem, err := os.ReadFile(s.cfg.TLSCAFile)
		if err != nil {
			return nil, caHash, err
		}
		if !roots.AppendCertsFromPEM(pem) {
			return nil, caHash, ErrInvalid
		}
		caHash = sha256.Sum256(pem)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = s.dialFleetEndpoint
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if err := s.pinFleetEndpointTLS(ctx, endpoint, transport.TLSClientConfig); err != nil {
		return nil, caHash, err
	}
	return transport, caHash, nil
}

type storageTransportKey struct{}
type storagePageTransport struct {
	endpoint   string
	target     fleetTLSTarget
	transport  *http.Transport
	caHash     [32]byte
	caFile     string
	requirePKI bool
	createdAt  time.Time
	sharedPool bool
}

const storagePagePoolLifetime = time.Minute

// Reuse TLS only for one lease, the registered SPKI pin and the exact
// Collection execution URL. Token bootstrap and other actions keep their own
// transport. Every request still supplies its resource-scoped bearer token.
func (s *Service) storagePageTransport(ctx context.Context, conn storageConnection) (context.Context, func(), error) {
	target := fleetTLSTarget{origin: conn.endpoint(), pin: conn.CenterTLSFingerprint}
	endpoint := strings.TrimRight(target.origin, "/") + "/api/node/v1/fleet/execution/storage/target"
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, target)
	transport, caHash, err := s.newFleetTransport(ctx, endpoint)
	if err != nil {
		return nil, nil, err
	}
	return context.WithValue(ctx, storageTransportKey{}, storagePageTransport{endpoint: endpoint, target: target, transport: transport, caHash: caHash,
		caFile: s.cfg.TLSCAFile, requirePKI: s.cfg.ManagedFleetTLS(), createdAt: time.Now()}), transport.CloseIdleConnections, nil
}

// Fresh windows are often only a few hundred rows. One bounded, service-owned
// pool reuses the actual HTTP/2 connection across those windows, without sharing
// token bootstrap or arbitrary endpoints. Trust changes evict the sole slot;
// idle connections expire and a short absolute lifetime refreshes system roots.
func (s *Service) reuseStoragePageTransport(ctx context.Context, conn storageConnection) (context.Context, error) {
	target := fleetTLSTarget{origin: conn.endpoint(), pin: conn.CenterTLSFingerprint}
	origin, err := url.Parse(target.origin)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil ||
		strings.Trim(origin.Path, "/") != "" || origin.RawQuery != "" || origin.Fragment != "" || target.pin == "" {
		return nil, ErrUnauthorized
	}
	endpoint := strings.TrimRight(target.origin, "/") + "/api/node/v1/fleet/execution/storage/target"
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, target)
	var currentCA [32]byte
	if s.cfg.TLSCAFile != "" {
		pem, err := os.ReadFile(s.cfg.TLSCAFile)
		if err != nil {
			s.closeStoragePagePool()
			return nil, err
		}
		currentCA = sha256.Sum256(pem)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closed:
		return nil, context.Canceled
	default:
	}
	pool := s.storagePagePool
	if pool != nil && (pool.endpoint != endpoint || pool.target != target || pool.caFile != s.cfg.TLSCAFile || pool.caHash != currentCA ||
		pool.requirePKI != s.cfg.ManagedFleetTLS() || time.Since(pool.createdAt) >= storagePagePoolLifetime) {
		pool.transport.CloseIdleConnections()
		s.storagePagePool = nil
		pool = nil
	}
	if pool == nil {
		pinCtx := context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: origin.Scheme + "://" + origin.Host, pin: target.pin})
		transport, caHash, err := s.newFleetTransport(pinCtx, endpoint)
		if err != nil {
			return nil, err
		}
		transport.ForceAttemptHTTP2 = true
		transport.MaxIdleConns = 2
		transport.MaxIdleConnsPerHost = 2
		transport.MaxConnsPerHost = storageWindowMax
		transport.IdleConnTimeout = 30 * time.Second
		pool = &storagePageTransport{endpoint: endpoint, target: target, transport: transport, caHash: caHash, caFile: s.cfg.TLSCAFile,
			requirePKI: s.cfg.ManagedFleetTLS(), createdAt: time.Now(), sharedPool: true}
		s.storagePagePool = pool
	}
	return context.WithValue(ctx, storageTransportKey{}, *pool), nil
}

func (s *Service) closeStoragePagePool() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storagePagePool != nil {
		s.storagePagePool.transport.CloseIdleConnections()
		s.storagePagePool = nil
	}
}

func (s *Service) storagePageTrustCurrent(ctx context.Context) bool {
	pool, shared := ctx.Value(storageTransportKey{}).(storagePageTransport)
	if !shared {
		return true
	}
	if pool.caFile != s.cfg.TLSCAFile || pool.requirePKI != s.cfg.ManagedFleetTLS() {
		return false
	}
	if pool.sharedPool {
		s.mu.Lock()
		current := s.storagePagePool
		valid := current != nil && current.transport == pool.transport && time.Since(pool.createdAt) < storagePagePoolLifetime
		s.mu.Unlock()
		if !valid {
			return false
		}
	}
	if s.cfg.TLSCAFile == "" {
		return true
	}
	pem, err := os.ReadFile(s.cfg.TLSCAFile)
	return err == nil && sha256.Sum256(pem) == pool.caHash
}

const (
	fleetResponseBytes = 1 << 20
	// Record commits include an event ID and may carry rejection details.
	collectionReceiptResponseBytes = 320 * maxRecordStreamBatchItems
)

func (s *Service) fleetHTTPHeaders(ctx context.Context, endpoint, token string, body []byte, headers map[string]string) (json.RawMessage, error) {
	return s.fleetHTTPHeadersLimit(ctx, endpoint, token, body, headers, fleetResponseBytes)
}

func (s *Service) fleetHTTPHeadersLimit(ctx context.Context, endpoint, token string, body []byte, headers map[string]string, responseLimit int) (json.RawMessage, error) {
	var transport *http.Transport
	pool, shared := ctx.Value(storageTransportKey{}).(storagePageTransport)
	target, pinned := ctx.Value(fleetTLSTargetKey{}).(fleetTLSTarget)
	if shared && pinned && target == pool.target && endpoint == pool.endpoint && ctx.Value(fleetBootstrapTLSKey{}) == nil {
		if !s.storagePageTrustCurrent(ctx) {
			pool.transport.CloseIdleConnections()
			return nil, ErrUnauthorized
		}
		transport = pool.transport
	} else {
		var err error
		transport, _, err = s.newFleetTransport(ctx, endpoint)
		if err != nil {
			return nil, err
		}
		defer transport.CloseIdleConnections()
	}
	requestTimeout := 20 * time.Second
	// Restart is the existing bounded Agent command (120s), not a generic RPC.
	if strings.HasSuffix(endpoint, "/api/node/v1/fleet/execution/infrastructure/restart") {
		requestTimeout = 130 * time.Second
	}
	client := http.Client{Transport: transport, Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(ErrFleetPeerUnavailable, err), sourcestream.NativeErrorInfo(err))
	}
	defer response.Body.Close()
	success := response.StatusCode == http.StatusOK || response.StatusCode == http.StatusAccepted &&
		strings.HasSuffix(endpoint, "/api/node/v1/fleet/execution/storage/target")
	if !success {
		responseLimit = fleetResponseBytes
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, int64(responseLimit)+1))
	if err != nil || len(raw) > responseLimit {
		return nil, sourcestream.WithNativeError(errors.Join(ErrInvalid, err), sourcestream.NativeErrorInfo(err))
	}
	return decodeFleetReply(endpoint, response.StatusCode, raw, success)
}
func decodeFleetReply(endpoint string, status int, raw []byte, success bool) (json.RawMessage, error) {
	if !success {
		// 保留旧业务分类，同时读取认证 Backend 的可选原生诊断。
		var conflict struct {
			Msg   string `json:"msg"`
			Error struct {
				Code       string                          `json:"code"`
				Path       string                          `json:"path"`
				Reason     string                          `json:"reason"`
				Diagnostic *sourcestream.NativeErrorDetail `json:"diagnostic,omitempty"`
			} `json:"error"`
			Data struct {
				CurrentRevision *int64 `json:"currentRevision"`
				Revision        *int64 `json:"revision"`
			} `json:"data"`
		}
		parseErr := json.Unmarshal(raw, &conflict)
		// Cloud storage uses the numeric code/msg envelope; Enterprise uses
		// error.code. Only preserve the fixed Stream reasons, never raw messages.
		if conflict.Error.Code == "" && strings.HasSuffix(endpoint, "/api/node/v1/fleet/execution/storage/target") && knownStreamOutputCode(conflict.Msg) {
			conflict.Error.Code = conflict.Msg
		}
		if (status == http.StatusServiceUnavailable || status == http.StatusBadRequest) &&
			conflict.Error.Code == unsv2.RuntimeResultUnavailable {
			return nil, &unsv2.Fault{Code: unsv2.RuntimeResultUnavailable, Message: "The Edge did not confirm the runtime result", Repair: unsv2.RuntimeResultReconcile}
		}
		if status == 422 && conflict.Error.Code == "RUNTIME_OPERATION_FAILED" {
			return nil, sourcestream.WithNativeError(&unsv2.Fault{Code: "RUNTIME_OPERATION_FAILED", Message: "Edge runtime operation failed", Diagnostic: conflict.Error.Diagnostic}, conflict.Error.Diagnostic)
		}
		if status == 409 && conflict.Error.Code == "VERSION_CONFLICT" {
			revision := conflict.Data.CurrentRevision
			if revision == nil {
				revision = conflict.Data.Revision
			}
			if parseErr != nil || revision == nil || *revision < 0 {
				return nil, &unsv2.Fault{Code: "VERSION_CONFLICT", Message: "Edge configuration changed; refresh before retrying"}
			}
			return nil, &FleetRevisionConflict{CurrentRevision: *revision}
		}
		if status == 409 && conflict.Error.Code == "DUPLICATE" {
			return nil, &unsv2.Fault{Code: "DUPLICATE", Message: "Edge runtime object identity or name already exists"}
		}
		if (status == 400 || status == 422) && conflict.Error.Code == "INVALID_REQUEST" {
			return nil, &unsv2.Fault{Code: "INVALID_REQUEST", Message: "Edge rejected the configuration", Path: conflict.Error.Path, Reason: conflict.Error.Reason}
		}
		peer := &fleetPeerError{Status: status, Code: conflict.Error.Code}
		if parseErr != nil {
			return nil, sourcestream.WithNativeError(errors.Join(peer, parseErr), sourcestream.NativeErrorInfo(parseErr))
		}
		return nil, sourcestream.WithNativeError(peer, conflict.Error.Diagnostic)
	}
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(ErrInvalid, err), sourcestream.NativeErrorInfo(err))
	}
	if envelope.Code != status || len(envelope.Data) == 0 {
		return nil, ErrInvalid
	}
	return envelope.Data, nil
}

func (s *Service) StartCollaborationWorker() {
	if s == nil {
		return
	}
	if s.cfg.LegacyMQTTEnabled && s.fleet != nil {
		s.fleet.reconcileLicenseRuntime()
	}
	if !s.CollaborationEnabled() {
		return
	}
	s.StartCollectionStorage()
	s.storageMu.Lock()
	if s.storageClosed || s.collabStarted {
		s.storageMu.Unlock()
		return
	}
	ctx := s.storageCtx
	if ctx == nil {
		ctx, s.storageCancel = context.WithCancel(context.Background())
		s.storageCtx = ctx
	}
	s.collabStarted = true
	type periodicWorker struct {
		work     func(context.Context)
		interval time.Duration
		timeout  time.Duration
	}
	workers := []periodicWorker{
		{s.reconcileFleetHeartbeat, fleetprotocol.HeartbeatInterval, 12 * time.Second},
		{s.reconcileConnectionSwitch, 3 * time.Second, 90 * time.Second},
		{s.ReconcileStorageDefinitions, 3 * time.Second, 20 * time.Second},
		// Ownership transfer and center-authoritative deployment workers are retired.
		{s.ReconcileFleetControlIntents, time.Second, 20 * time.Second},
		// Source-output consumers and center Stream coordination are retired.
		// Collection storage owns the only cross-node business-data delivery path.
	}
	if runtimeenv.IsK3s() {
		workers = append(workers, periodicWorker{s.restoreFleetOverlay, 15 * time.Second, 30 * time.Second})
	}
	s.storageWg.Add(len(workers) + 1)
	s.storageMu.Unlock()

	go func() { defer s.storageWg.Done(); s.runManagement(ctx) }()
	for _, w := range workers {
		go func(w periodicWorker) {
			defer s.storageWg.Done()
			s.runFleetWorker(ctx, w.work, w.interval, w.timeout)
		}(w)
	}
}

type fleetPeerError struct {
	Status int
	Code   string
}

func (e *fleetPeerError) Error() string {
	return fmt.Sprintf("Fleet peer rejected operation: status=%d code=%s", e.Status, e.Code)
}
func (e *fleetPeerError) Unwrap() error {
	if e.Status == 409 && e.Code == "COLLECTION_DEFINITION_PENDING" {
		return ErrFleetDefinitionPending
	}
	if e.Status == 409 && e.Code == "COLLECTION_REVISION_CONFLICT" {
		return ErrFleetCollectionRevisionChanged
	}
	if e.Status == 403 && e.Code == "EDGE_METADATA_READ_ONLY" {
		return ErrFleetMetadataNotAllowed
	}
	if e.Status == 403 && e.Code == "EDGE_SSH_DISABLED" {
		return ErrFleetSSHNotAllowed
	}
	if e.Status == 403 && e.Code == "EDGE_CONTROL_DISABLED" {
		return ErrFleetControlNotAllowed
	}
	if e.Status == 403 && e.Code == "AUTHORIZATION_REVOKED" {
		return ErrFleetAuthorizationRevoked
	}
	switch e.Status {
	case 401, 403:
		return ErrUnauthorized
	case 409:
		return repo.ErrConflict
	case 400:
		if e.Code == "UNSUPPORTED_OPERATION" {
			return repo.ErrStorageOperation
		}
		return ErrInvalid
	case 404:
		return repo.ErrNotFound
	case 502, 503, 504:
		return ErrFleetPeerUnavailable
	}
	return nil
}
func (s *Service) CheckFleetHealth(ctx context.Context, nodeID string) (any, error) {
	if !license.Default().IsHost() {
		return nil, ErrUnauthorized
	}
	node, err := s.fleetRepo.CollaborationNode(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	networkStatus, networkAddresses := s.fleetNetworkStatus(ctx, nodeID, node.NetworkNodeID)
	mode := fleetprotocol.NetworkModeDirect
	if s.cfg.HeadscaleOrigin != "" {
		mode = fleetprotocol.NetworkModeTailscale
		networkStatus = "unchecked"
	}
	status := map[string]any{"networkMode": mode, "centerType": "enterprise", "networkStatus": networkStatus, "networkAddresses": networkAddresses, "endpointStatus": "unreachable", "businessStatus": "unavailable", "checkedAt": time.Now().UnixMilli(), "reason": "ENDPOINT_UNREACHABLE"}
	online := false
	if node.ManagementTransport != "" {
		s.managementStatus(&node)
		status["reportTransport"] = node.ReportTransport
		status["reportCarrier"] = node.ReportCarrier
		status["reportStatus"] = node.ReportStatus
		status["dataTransport"] = node.DataTransport
		status["managementTransport"] = node.ManagementTransport
		status["managementStatus"] = "offline"
		status["reason"] = "MANAGEMENT_OFFLINE"
		if b, e := s.currentManagementBinding(node.FleetCollaborationNode); e == nil && s.validManagement(ctx, b) {
			online = s.management.hub.Online(b)
		}
		if online {
			status["managementStatus"] = "online"
		}
	} else if s.legacyCallbackAllowed() {
		endpoint, err := url.Parse(node.Endpoint)
		if err != nil || endpoint.Hostname() == "" {
			return status, nil
		}
		port := endpoint.Port()
		if port == "" {
			port = "443"
		}
		conn, err := s.dialFleetEndpoint(ctx, "tcp", net.JoinHostPort(endpoint.Hostname(), port))
		if err == nil {
			_ = conn.Close()
			online = true
		}
	}
	if online {
		status["endpointStatus"] = "reachable"
		if mode == fleetprotocol.NetworkModeTailscale {
			networkStatus = "online"
			status["networkStatus"] = networkStatus
		}
		capabilities, err := s.CallFleetNode(ctx, nodeID, "capabilities.get", "node", struct{}{})
		if err == nil {
			status["businessStatus"] = "available"
			status["reason"] = ""
			status["capabilities"] = capabilities
			status["infrastructureStatus"] = "unavailable"
			probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			snapshot, probeErr := s.fleetInfrastructureSnapshot(probeCtx, nodeID)
			cancel()
			if probeErr == nil {
				status["infrastructureStatus"] = "available"
				status["containerCount"] = fleetprotocol.SummarizeContainers(snapshot.Snapshot.Containers.Containers).Total
				status["unhealthyContainerCount"] = fleetAbnormalContainerCount(snapshot.Snapshot.Containers.Containers)
			}
		} else {
			status["reason"] = "TLS_AUTH_OR_BACKEND_UNAVAILABLE"
		}
	}
	lastConnectedAt, err := s.fleetRepo.RecordCollaborationHealth(ctx, nodeID, networkStatus, status["businessStatus"].(string), status["checkedAt"].(int64))
	status["lastConnectedAt"] = lastConnectedAt
	return status, err
}

// Native installs use OS routes. Isolated/userspace Tailscale deployments may
// explicitly provide their own SOCKS listener; only literal overlay IPs use it.
func (s *Service) dialFleetEndpoint(ctx context.Context, network, address string) (net.Conn, error) {
	// Relayed overlay paths can need a TCP retransmission. Keep a bounded dial
	// budget within the existing 20s request/30s handler deadlines.
	base := &net.Dialer{Timeout: 10 * time.Second}
	if runtimeenv.IsK3s() && isFleetOverlayAddress(address) {
		s.overlay.mu.Lock()
		server := s.overlay.server
		s.overlay.mu.Unlock()
		if server != nil {
			return server.Dial(ctx, network, address)
		}
	}
	if s.cfg.NetworkSOCKSAddress != "" {
		useOverlay, err := s.fleetOverlayProxyEnabled(ctx, address)
		if err != nil {
			return nil, err
		}
		if useOverlay {
			dialer, err := s.fleetSOCKSDialer(s.cfg.NetworkSOCKSAddress, base)
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, address)
		}
	}
	return base.DialContext(ctx, network, address)
}

func (s *Service) fleetOverlayProxyEnabled(ctx context.Context, address string) (bool, error) {
	if !fleetprotocol.IsUserspaceOverlayAddress(address) {
		return false, nil
	}
	if !s.cfg.NetworkSOCKSAuth {
		return true, nil
	}
	// Enterprise direct connections can use addresses in the same ranges as
	// the embedded overlay, for example on a customer-managed VPN.
	agent, ok := s.localAgent.(localFleetNetwork)
	if !ok {
		return false, ErrFleetAgentUnavailable
	}
	status, err := agent.NetworkStatus(ctx)
	if err != nil {
		return false, err
	}
	return status.Mode == fleetprotocol.NetworkModeTailscale, nil
}

func (s *Service) fleetSOCKSDialer(address string, forward proxy.Dialer) (proxy.ContextDialer, error) {
	if s.cfg.NetworkSOCKSAuth {
		agent, ok := s.localAgent.(interface {
			OverlaySOCKSDialer(string, proxy.Dialer) (proxy.ContextDialer, error)
		})
		if !ok {
			return nil, ErrFleetAgentUnavailable
		}
		return agent.OverlaySOCKSDialer(address, forward)
	}
	dialer, err := proxy.SOCKS5("tcp", address, nil, forward)
	if err != nil {
		return nil, err
	}
	return dialer.(proxy.ContextDialer), nil
}

func fleetNodePath(scope string) (string, bool) {
	paths := map[string]string{"runtime.execute": "/runtime/execute", "infrastructure.snapshot": "/infrastructure/snapshot", "infrastructure.detail": "/infrastructure/detail", "infrastructure.logs": "/infrastructure/logs", "infrastructure.restart": "/infrastructure/restart", "storage.get": "/storage/get", "collections.catalog": "/collections/catalog", "users.apply": "/users/apply", "capabilities.get": "/capabilities/get"}
	paths["alarms.rules.get"] = "/alarms/rules/get"
	paths["alarms.rules.put"] = "/alarms/rules/put"
	for _, action := range []string{"list", "logs", "operation", "control.start", "control.stop", "control.restart"} {
		paths["infrastructure.runtime."+action] = "/infrastructure/runtime"
	}
	path, ok := paths[scope]
	return path, ok
}
