package unsv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/sourcestream"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

// Only the signed Stream host may dispatch this effect. It is intentionally
// absent from PrepareFleetRuntime and the public UNS operation registry.
const FleetSourceHTTPRequest = "sourceHTTPRequest"

// Fleet transports the existing document/lifecycle operations. It never adds a
// second configuration schema or execution engine and never impersonates a user.
type FleetRuntimeRequest struct {
	NodeID    string          `json:"nodeId"`
	Operation string          `json:"operation"`
	Data      json.RawMessage `json:"data"`
}
type FleetRuntimePacket struct {
	HiddenStreamIDs []int64             `json:"hiddenStreamIds,omitempty"`
	EngineerScope   *FleetEngineerScope `json:"engineerScope,omitempty"`
	Operation       string              `json:"operation"`
	Data            json.RawMessage     `json:"data"`
	Permissions     []string            `json:"permissions"`
	Actor           string              `json:"actor"`
	ReadOnly        bool                `json:"readOnly"`
	MCPRestricted   bool                `json:"mcpRestricted"`
	MCPScopes       []string            `json:"mcpScopes"`
}

func fleetNativePermissions() []string {
	// Use the native resource contract, so adding a business resource does not
	// require a second Fleet permission list. Include secondary write guards.
	keys := map[string]bool{"uns.read": true, "uns.write": true, "uns.delete": true, "uns.manage": true}
	for _, operation := range ResourceOperations() {
		if operation.Permission != "" {
			keys[operation.Permission] = true
		}
	}
	permissions := make([]string, 0, len(keys))
	for key := range keys {
		permissions = append(permissions, key)
	}
	sort.Strings(permissions)
	return permissions
}

func fleetNativeOperation(name string) (ResourceOperation, bool) {
	switch name {
	case StreamReleaseStatusGet, StreamRolloutEvidenceGet:
		return ResourceOperation{Name: name, Permission: "uns.stream.manage", MinPermission: 3}, true
	case "sourceCertificateProbeCandidate", "sourceCertificateActivate":
		// Candidate keys and the activation token stay in Edge local management.
		return ResourceOperation{}, false
	}
	if name == "sourceSubscriptionExchange" {
		return ResourceOperation{Name: name, Permission: "uns.source", MinPermission: 1}, true
	}
	// Catalog has no resource discriminator, but uses the same read permission
	// and audience filtering as the local UNS schema discovery entry point.
	if name == "catalog" || name == "transactionStatus" {
		return ResourceOperation{Name: name, Permission: "uns.read", MinPermission: 1}, true
	}
	if name == "recordTransactionExecute" {
		return ResourceOperation{Name: name, Permission: "uns.write", Mutation: "transaction", MinPermission: 2}, true
	}
	return FindResourceOperation(name)
}

type fleetRolloutSourceProbeKey struct{}

// WithFleetRolloutSourceProbe permits the rollout worker to sign its frozen
// point. Callers of the generic Fleet runtime use the public probe contract.
func WithFleetRolloutSourceProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, fleetRolloutSourceProbeKey{}, true)
}

func PrepareFleetRuntime(ctx context.Context, req FleetRuntimeRequest) (FleetRuntimePacket, error) {
	var packet FleetRuntimePacket
	op, ok := fleetNativeOperation(req.Operation)
	if !ok || !ResourceAllowed(ctx, op) {
		return packet, problem("FORBIDDEN", "native runtime operation not allowed")
	}
	if op.Request != "" {
		validate := validateFleetResourceRequest
		if op.Name == "sourceProbe" && ctx.Value(fleetRolloutSourceProbeKey{}) != true {
			validate = validateResourceRequest
		}
		if _, err := validate(op, req.Data); err != nil {
			return packet, err
		}
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasIdentity(subject) {
		return packet, problem("UNAUTHENTICATED", "authenticated principal required")
	}
	packet = FleetRuntimePacket{Operation: req.Operation, Data: req.Data, Actor: fmt.Sprintf("%d/%d/%s", subject.UserID, subject.APIKeyID, subject.MCPGrantID), ReadOnly: subject.AuthType == "apiKey" && subject.APIKeyPermission == "read_only", MCPRestricted: subject.MCPRestricted}
	permissions := fleetNativePermissions()
	for _, permission := range permissions {
		if contextx.HasResource(subject, permission) {
			packet.Permissions = append(packet.Permissions, permission)
		}
	}
	// Preserve consent boundaries, but never send unrelated or administrator scopes.
	for _, scope := range subject.MCPScopes {
		if contains(permissions, scope) || scope == "uns.model.manage" {
			packet.MCPScopes = append(packet.MCPScopes, scope)
		}
	}
	return packet, nil
}
func runtimeUsesStreamVisibility(op ResourceOperation) bool {
	switch op.Name {
	case "sourceDocumentGet", "sourceRuntimeGet", "sourceImpact", "sourceDocumentDelete", "sourceDocumentUpdate", "sourceDocumentStateUpdate", "sourceNativeCredentialsUpdate", "sourceCertificateActivate", StreamReleaseStatusGet, StreamRolloutEvidenceGet:
		return true
	}
	return op.Resource == "stream"
}

func runtimeTargetsOneStream(name string) bool {
	return name == "streamDocumentGet" || name == "streamProgramInvoke"
}

// Bind the center directory decision before signing. An older Edge cannot verify
// the packet digest if it drops a nonempty visibility restriction.
func (packet *FleetRuntimePacket) BindStreamVisibility(ctx context.Context, nodeID string) error {
	op, _ := fleetNativeOperation(packet.Operation)
	if !runtimeUsesStreamVisibility(op) {
		return nil
	}
	if runtimeTargetsOneStream(op.Name) {
		// The packet signature binds both the operation and its single target.
		var fields map[string]json.RawMessage
		if err := Decode(packet.Data, &fields); err != nil {
			return err
		}
		id, err := nativeID(fields, "id")
		if err != nil {
			return err
		}
		packet.HiddenStreamIDs = nil
		return requireVisibleNativeStream(ctx, nodeID, id)
	}
	ctx, err := repo.BindStreamVisibility(ctx, nodeID)
	if err != nil {
		return err
	}
	packet.HiddenStreamIDs = repo.HiddenStreams(ctx)
	return nil
}
func FleetRuntimeTarget(packet FleetRuntimePacket) string {
	raw, _ := json.Marshal(packet)
	sum := sha256.Sum256(raw)
	return packet.Operation + ":" + hex.EncodeToString(sum[:])
}
func (s *Service) ExecuteFleetRuntime(ctx context.Context, peer, target string, packet FleetRuntimePacket) (any, error) {
	if peer == "" || target != FleetRuntimeTarget(packet) || len(packet.Actor) == 0 || len(packet.Actor) > 256 {
		return nil, problem("FORBIDDEN", "runtime request does not match signed capability")
	}
	if packet.Operation == FleetSourceHTTPRequest {
		if peer == "local" || packet.ReadOnly || packet.EngineerScope != nil {
			return nil, problem("FORBIDDEN", "writable Fleet Stream authority required")
		}
	} else if _, ok := fleetNativeOperation(packet.Operation); !ok {
		return nil, invalid("operation", "native operation required")
	}
	subject := contextx.Subject{AuthType: "fleetTask", FleetTask: &contextx.FleetTaskSubject{NodeID: peer, Scope: "runtime.execute", ResourceID: target, GrantID: packet.Actor}, ResourceKeys: map[string]struct{}{}, MCPRestricted: packet.MCPRestricted, MCPScopes: packet.MCPScopes}
	permissions := fleetNativePermissions()
	for _, permission := range packet.Permissions {
		if !contains(permissions, permission) {
			return nil, problem("FORBIDDEN", "invalid runtime permission")
		}
		subject.ResourceKeys[permission] = struct{}{}
	}
	if packet.ReadOnly {
		subject.AuthType = "apiKey"
		subject.APIKeyPermission = "read_only"
	}
	if packet.EngineerScope != nil {
		if err := packet.EngineerScope.authorize(packet.Operation, packet.Data); err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, fleetEngineerScopeKey{}, packet.EngineerScope)
		subject.FleetTask.EngineerAction = packet.EngineerScope.Action
		subject.FleetTask.EngineerSiteWide = packet.EngineerScope.All
	}
	{
		// The center authenticates and constrains this caller. Its user/API key
		// is not an Edge IAM identity. Recheck the signed permission snapshot
		// within this bounded synchronous call, retaining MCP consent, redaction
		// and per-mutation permission checks. Never substitute a local user.
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		execution := &Service{
			autoIndex:        s.autoIndex,
			recordChangesKey: s.recordChangesKey,
			sessionAuth:      s.sessionAuth,
			metadata:         s.metadata,
			stop:             s.stop,
			done:             s.done,
			dataWork:         s.dataWork,
			sourceRuntime:    s.sourceRuntime,
			edgeConfig:       s.edgeConfig,
			queryCursorKey:   s.queryCursorKey,
		}
		execution.refresh = func(check context.Context, actor contextx.Subject) (contextx.Subject, error) {
			if err := check.Err(); err != nil {
				return contextx.Subject{}, err
			}
			if actor.FleetTask == nil || actor.FleetTask.Scope != "runtime.execute" || actor.FleetTask.ResourceID != target || actor.FleetTask.NodeID != peer {
				return contextx.Subject{}, problem("FORBIDDEN", "invalid remote authorization snapshot")
			}
			return actor, nil
		}
		bounded = repo.WithHiddenStreams(bounded, packet.HiddenStreamIDs)
		bounded = contextx.WithSubject(bounded, subject)
		switch packet.Operation {
		case FleetSourceHTTPRequest:
			return execution.fleetSourceHTTPRequest(bounded, packet.Data)
		case "sourceSubscriptionExchange":
			return execution.exchangeSourceSubscription(bounded, packet.Data)
		case StreamReleaseStatusGet:
			return execution.streamReleaseStatus(bounded, packet.Data)
		case StreamRolloutEvidenceGet:
			return execution.streamRolloutEvidence(bounded, packet.Data)
		default:
			return execution.Execute(bounded, packet.Operation, packet.Data)
		}
	}
}

func (s *Service) fleetSourceHTTPRequest(ctx context.Context, raw []byte) (any, error) {
	subject, _ := contextx.SubjectFrom(ctx)
	for _, key := range []string{"uns.source", "uns.read", "uns.write"} {
		if require(ctx, key) != nil || subject.MCPRestricted && !mcpaccess.Has(subject, key) {
			return nil, problem("FORBIDDEN", "Source request permission required")
		}
	}
	var request struct {
		ID             string          `json:"id"`
		ConfigRevision int64           `json:"configRevision"`
		Options        json.RawMessage `json:"options"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, invalid("request", "invalid Source request")
	}
	id, err := strconv.ParseInt(request.ID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != request.ID || request.ConfigRevision <= 0 {
		return nil, invalid("request", "positive Source ID and configuration revision required")
	}
	if s.sourceRuntime == nil {
		return nil, problem("UNAVAILABLE", "Source runtime unavailable")
	}
	result, err := s.sourceRuntime.EdgeHTTPRequest(ctx, id, request.ConfigRevision, request.Options)
	switch {
	case err == nil:
		return result, nil
	case errors.Is(err, sourcestream.ErrEdgeReferenceRejected):
		return nil, problem("EDGE_SOURCE_REFERENCE_REJECTED", "Edge HTTP Source reference rejected")
	case errors.Is(err, streamexec.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return nil, problem("SOURCE_READ_TIMEOUT", "Edge HTTP request deadline exceeded")
	default:
		return runtimeOperationResult(nil, err)
	}
}

// The target point is part of the signed Fleet intent and is not accepted by
// the public Source probe. Validate it separately from the common request.
func validateFleetSourceProbeRequest(op ResourceOperation, raw []byte) (map[string]json.RawMessage, error) {
	var request map[string]json.RawMessage
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	ref, exists := request["resourceRef"]
	if !exists {
		return validateResourceRequest(op, raw)
	}
	point := resourceString(request, "resourceRef")
	if !rolloutEvidenceText(point, 2048) ||
		resourceString(request, "mode") != "data" || string(request["dryRun"]) != "false" {
		return nil, invalid("resourceRef", "a live data check requires a resource reference")
	}
	delete(request, "resourceRef")
	native, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	fields, err := validateResourceRequest(op, native)
	if err == nil {
		fields["resourceRef"] = ref
	}
	return fields, err
}

// Fleet management can request full Stream documents. The shared list contract
// remains summary-only, and execution checks the caller's management permission.
func validateFleetStreamProgramListRequest(op ResourceOperation, raw []byte) (map[string]json.RawMessage, error) {
	var request map[string]json.RawMessage
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	includeDocument, exists := request["includeDocument"]
	if !exists {
		return validateResourceRequest(op, raw)
	}
	var full *bool
	if err := json.Unmarshal(includeDocument, &full); err != nil || full == nil {
		return nil, invalid("includeDocument", "boolean required")
	}
	delete(request, "includeDocument")
	native, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	fields, err := validateResourceRequest(op, native)
	if err == nil {
		fields["includeDocument"] = includeDocument
	}
	return fields, err
}
