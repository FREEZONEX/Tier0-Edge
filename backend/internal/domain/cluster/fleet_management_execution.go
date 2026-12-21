package cluster

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"backend/internal/domain/unsv2"
	"backend/internal/fleetlink"
	"backend/internal/repo"
	"backend/internal/unsref"

	"github.com/google/uuid"
)

// Only local generated Fleet handlers are installed by the Backend. Neither
// the caller nor the transport supplies a method, URL, cookie or API key.
func (s *Service) BindFleetExecution(handler http.Handler) { s.fleetExecution.Store(&handler) }

func managementPath(req fleetlink.Request) (string, error) {
	if req.ReceiptOnly && req.Scope != "infrastructure.restart" {
		return "", ErrInvalid
	}
	if req.Resource == "" || len(req.Resource) > 512 || len(req.Body) > fleetlink.MaxBody || !json.Valid(req.Body) {
		return "", ErrInvalid
	}
	for key, value := range req.Headers {
		if req.Scope != "controls.invoke" || (key != "Idempotency-Key" && key != "X-Control-Capability-Version" && key != "X-Control-Expires-At") || len(value) > 256 || strings.ContainsAny(value, "\r\n") {
			return "", ErrInvalid
		}
	}
	if path, ok := fleetNodePath(req.Scope); ok {
		return "/api/node/v1/fleet/execution" + path, nil
	}
	if !unsref.ValidMetadataID(req.Resource) {
		return "", ErrInvalid
	}
	base := "/openapi/v1/controls/" + req.Resource
	switch req.Scope {
	case "controls.discover":
		if req.Resource == "node" {
			return "/openapi/v1/controls/discover", nil
		}
	case "controls.describe":
		return base + "/describe", nil
	case "controls.get":
		return base + "/invocations/get", nil
	case "controls.invoke":
		return base + "/invoke", nil
	}
	return "", ErrUnauthorized
}

func (s *Service) callManagement(ctx context.Context, b fleetlink.Binding, claims FleetServiceClaims, req fleetlink.Request) (json.RawMessage, error) {
	path, err := managementPath(req)
	if err != nil {
		return nil, err
	}
	if !s.validManagement(ctx, b) {
		return nil, ErrUnauthorized
	}
	claims.SessionID = s.management.hub.SessionID(b)
	if claims.SessionID == "" {
		return nil, ErrFleetPeerUnavailable
	}
	claims.RequestHash = operationDigest(req, claims)
	s.mu.Lock()
	req.Token, err = s.signFleetToken(claims)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	timeout := 20 * time.Second
	if req.ReceiptOnly {
		timeout = 3 * time.Second
	} else if req.Scope == "infrastructure.restart" {
		timeout = 130 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := s.management.hub.Call(ctx, b, claims.TokenID, req)
	if err != nil {
		return nil, errors.Join(ErrFleetPeerUnavailable, err)
	}
	return decodeFleetReply(path, result.Status, result.Body, result.Status == http.StatusOK)
}

type fleetExecutionWriter struct {
	header   http.Header
	status   int
	limit    int
	body     bytes.Buffer
	tooLarge bool
}

func (w *fleetExecutionWriter) Header() http.Header { return w.header }
func (w *fleetExecutionWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}
func (w *fleetExecutionWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	if w.body.Len()+len(p) > w.limit {
		w.tooLarge = true
		return 0, http.ErrContentLength
	}
	return w.body.Write(p)
}
func managementError(status int, code string) fleetlink.Result {
	body, _ := json.Marshal(map[string]any{"code": status, "error": map[string]string{"code": code}})
	return fleetlink.Result{Status: status, Body: body}
}
func managementUnknown() fleetlink.Result {
	return managementError(503, unsv2.RuntimeResultUnavailable)
}

func (s *Service) dispatchManagement(ctx context.Context, path string, req fleetlink.Request) (result fleetlink.Result) {
	return s.dispatchFleetExecution(ctx, path, req, fleetlink.MaxBody)
}

func (s *Service) dispatchFleetExecution(ctx context.Context, path string, req fleetlink.Request, limit int) (result fleetlink.Result) {
	defer func() {
		if recover() != nil {
			result = managementUnknown()
		}
	}()
	handler := s.fleetExecution.Load()
	if handler == nil || ctx.Err() != nil {
		return managementUnknown()
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(req.Body))
	if err != nil {
		return managementError(400, "INVALID_REQUEST")
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+req.Token)
	for key, value := range req.Headers {
		r.Header.Set(key, value)
	}
	w := &fleetExecutionWriter{header: make(http.Header), limit: limit}
	(*handler).ServeHTTP(w, r)
	if w.tooLarge || w.status == 0 || !json.Valid(w.body.Bytes()) {
		return managementUnknown()
	}
	return fleetlink.Result{Status: w.status, Body: w.body.Bytes()}
}

// Include the actor, permissions, revision, automatic flag, business body and
// fixed control headers. A fresh service token is not a change of parameters.
func operationDigest(req fleetlink.Request, claims FleetServiceClaims) string {
	return fleetlink.OperationDigest(req, claims.Subject, claims.GrantID, claims.GrantRevision, claims.Automatic)
}

// Read operations may be repeated and must not retain logs or snapshots.
// Unknown runtime operations are conservatively journaled, then rejected by
// the existing operation allowlist if unsupported.
func managementWrite(req fleetlink.Request) bool {
	switch req.Scope {
	case "controls.invoke", "infrastructure.restart", "users.apply", "alarms.rules.put":
		return true
	case "runtime.execute":
		var envelope struct {
			Payload struct {
				Operation string `json:"operation"`
			} `json:"payload"`
		}
		if json.Unmarshal(req.Body, &envelope) != nil {
			return true
		}
		op, ok := unsv2.FindResourceOperation(envelope.Payload.Operation)
		return !ok || op.Mutation != "" || envelope.Payload.Operation == "streamProgramInvoke"
	default:
		return strings.HasPrefix(req.Scope, "infrastructure.runtime.control.")
	}
}

// Receipts survive reconnects and process restarts but contain no plaintext
// business data, service token or caller credential.
func (s *Service) receiptCipher() (cipher.AEAD, error) {
	s.mu.Lock()
	identity, err := s.fleetIdentity()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	key, err := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	if err != nil {
		return nil, err
	}
	secret := sha256.Sum256(append([]byte("tier0-fleet-v2-receipt\x00"), key...))
	block, err := aes.NewCipher(secret[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *Service) executeManagement(ctx context.Context, b fleetlink.Binding, session, id string, req fleetlink.Request, accept func()) fleetlink.Result {
	denied := managementError(403, "FLEET_UNAUTHORIZED")
	path, err := managementPath(req)
	if err != nil || ctx.Err() != nil {
		return denied
	}
	c, state, ok := s.managementConnection(ctx)
	if !ok || c.CenterID != b.Center || c.NodeID != b.Node || c.ManagementTransport != b.Mode || c.RegisteredAt != b.Registered || state != "ready" && req.Scope != "capabilities.get" {
		return denied
	}
	ctx = context.WithValue(ctx, managementContextKey{}, b)
	claims, err := s.VerifyFleetServiceToken(ctx, req.Token, req.Scope, req.Resource)
	if err != nil || claims.TokenID != id || session == "" || claims.SessionID != session || claims.RequestHash != operationDigest(req, claims) {
		return denied
	}
	if req.Scope == "infrastructure.restart" || strings.HasPrefix(req.Scope, "infrastructure.runtime.control.") || req.Scope == "controls.invoke" {
		if s.CheckFleetControlAccess() != nil {
			return managementError(403, "EDGE_CONTROL_DISABLED")
		}
	}
	if !managementWrite(req) {
		accept()
		return s.dispatchManagement(ctx, path, req)
	}
	// Correlation IDs identify an individual RPC. A restart retains its
	// original business operation ID across reconnects and receipt lookups.
	if req.Scope == "infrastructure.restart" {
		var input struct {
			Payload fleetInfrastructureRequest `json:"payload"`
		}
		if json.Unmarshal(req.Body, &input) != nil || input.Payload.OperationID == "" {
			return managementError(400, "INVALID_REQUEST")
		}
		id = uuid.NewSHA1(uuid.NameSpaceURL, []byte("fleet/restart/"+input.Payload.OperationID)).String()
	}
	lookup := req.ReceiptOnly
	req.ReceiptOnly = false
	fingerprint := operationDigest(req, claims)
	aead, err := s.receiptCipher()
	if err != nil {
		return managementUnknown()
	}
	var first bool
	var stored []byte
	if lookup {
		stored, err = s.fleetRepo.ManagementReceipt(ctx, b.Center, b.Installation, id, fingerprint)
	} else {
		first, stored, err = s.fleetRepo.ClaimManagementOperation(ctx, b.Center, b.Installation, id, fingerprint, time.Now().Add(24*time.Hour).UnixMilli())
	}
	if errors.Is(err, repo.ErrConflict) {
		return managementError(409, "OPERATION_ID_CONFLICT")
	}
	if err != nil {
		return managementUnknown()
	}
	associated := []byte(b.Center + "/" + b.Installation + "/" + id + "/" + fingerprint)
	if !first {
		raw, err := aead.Open(nil, nil, stored, associated)
		var previous fleetlink.Result
		if err != nil || json.Unmarshal(raw, &previous) != nil {
			return managementUnknown()
		}
		return previous
	}
	accept()
	result := s.dispatchManagement(ctx, path, req)
	raw, _ := json.Marshal(result)
	sealed := aead.Seal(nil, nil, raw, associated)
	// Cancellation can race a committed action. Save its final receipt even
	// when this particular caller can no longer receive the response.
	persist, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer stop()
	if s.fleetRepo.CompleteManagementOperation(persist, b.Center, b.Installation, id, fingerprint, sealed) != nil {
		return managementUnknown()
	}
	return result
}
