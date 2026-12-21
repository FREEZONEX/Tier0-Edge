package cluster

import (
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsv2"
	"backend/internal/fleetprotocol"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"

	"backend/internal/runtimeenv"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/proxy"

	"backend/internal/fleetlink"
	"backend/internal/repo"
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

func verifyFleetToken(token, public string) (FleetServiceClaims, error) {
	claims, err := fleetprotocol.VerifyServiceToken(token, public)
	if err != nil {
		return claims, ErrUnauthorized
	}
	return claims, nil
}

// VerifyFleetServiceToken pins the center identity persisted during TLS enrollment.
func (s *Service) VerifyFleetServiceToken(ctx context.Context, token, scope, resource string) (FleetServiceClaims, error) {
	if fleetCenterScope(scope) {
		return FleetServiceClaims{}, ErrUnauthorized
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	if err != nil {
		return FleetServiceClaims{}, err
	}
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
	issuer, public := connection.CenterID, connection.CenterPublicKey
	claims, err := verifyFleetToken(token, public)
	if err != nil || claims.Issuer != issuer || claims.Audience != identity.InstallationID || claims.Scope != scope || claims.ResourceID != resource {
		return claims, ErrUnauthorized
	}
	if claims.Subject != "center:"+issuer {
		return claims, ErrUnauthorized
	}
	return claims, nil
}

func (s *Service) fleetHTTP(ctx context.Context, endpoint, token string, body []byte) (json.RawMessage, error) {
	return s.fleetHTTPHeaders(ctx, endpoint, token, body, nil)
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
