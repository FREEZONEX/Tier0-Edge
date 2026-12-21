package unsv2

import (
	"context"
	"encoding/json"
	"slices"

	"backend/internal/contextx"
	"backend/internal/repo"
)

// Only the center constructs this value from current role memberships.
// It is covered, along with the operation and payload, by FleetRuntimeTarget.
type FleetEngineerScope struct {
	Action    string   `json:"action"`
	All       bool     `json:"all,omitempty"`
	StreamIDs []string `json:"streamIds,omitempty"`
}

type fleetEngineerScopeKey struct{}

type engineerOperation struct {
	action   string
	siteOnly bool
	list     bool
	keys     []string
}

func engineerRuntimeOperation(name string) engineerOperation {
	readStream := []string{"uns.stream", "uns.stream.manage", "uns.read"}
	readSource := []string{"uns.source", "uns.read", "uns.source.manage"}
	editStream := []string{"uns.stream.manage", "uns.stream", "uns.source", "uns.read", "uns.write"}
	switch name {
	case "streamProgramList":
		return engineerOperation{action: "read", list: true, keys: readStream}
	case "streamDocumentGet", "streamObservationGet", "streamDiagnosticRecords", "streamProgramVersionsList", "streamRunsList", "streamRunGet":
		return engineerOperation{action: "read", keys: readStream}
	case "sourceDocumentList", "sourceDocumentGet", "sourceProtocolsList", "sourceResourceCatalog", "sourceCertificateStatus":
		return engineerOperation{action: "read", siteOnly: true, keys: readSource}
	case "sourceDocumentCreate", "sourceDocumentUpdate", "sourceDiscover", "sourceOpcuaPointsDiscover", "sourceOpcuaEndpoints", "sourceProbe", "sourceImpact":
		return engineerOperation{action: "edit", siteOnly: true, keys: readSource}
	case "streamDocumentCreate", "streamDocumentValidate":
		return engineerOperation{action: "edit", siteOnly: true, keys: editStream}
	case "streamDocumentUpdate":
		return engineerOperation{action: "edit", keys: editStream}
	case "streamProgramDeploy", "streamDocumentDisable":
		return engineerOperation{action: "deploy", keys: []string{"uns.stream", "uns.stream.manage", "uns.stream.deploy", "uns.source", "uns.read", "uns.write"}}
	case "streamProgramInvoke":
		return engineerOperation{action: "execute", keys: []string{"uns.stream", "uns.stream.execute", "uns.source", "uns.read", "uns.write"}}
	}
	return engineerOperation{}
}

func (grant FleetEngineerScope) authorize(operation string, data json.RawMessage) error {
	op := engineerRuntimeOperation(operation)
	denied := problem("FORBIDDEN", "Operation is outside the engineer role scope")
	if op.action == "" || grant.Action != op.action || (!grant.All && (len(grant.StreamIDs) == 0 || op.siteOnly)) {
		return denied
	}
	var fields map[string]json.RawMessage
	if err := Decode(data, &fields); err != nil || fields == nil {
		return invalid("data", "object required")
	}
	if fields["items"] != nil || fields["credentials"] != nil || fields["rolloutEvidence"] != nil {
		return denied
	}
	// Source probes with device data can execute custom protocol reads.
	if operation == "sourceProbe" && resourceString(fields, "mode") != "connection" {
		return denied
	}
	if operation == "streamProgramInvoke" && (resourceString(fields, "entryId") == "" || resourceString(fields, "expectedActiveVersion") == "") {
		return denied
	}
	// The run lookup checks the owner on the returned native row. Lists push
	// the authorized IDs into their query before counting or selecting a page.
	if !grant.All && !op.list && operation != "streamRunGet" && !slices.Contains(grant.StreamIDs, resourceString(fields, "id")) {
		return denied
	}
	return nil
}

// The temporary keys apply to exactly one native call. Never attach them to
// the user's session, API key, or a subsequent request.
func PrepareEngineerRuntime(ctx context.Context, req FleetRuntimeRequest) (FleetRuntimePacket, error) {
	actor, ok := contextx.SubjectFrom(ctx)
	op := engineerRuntimeOperation(req.Operation)
	if !ok || actor.AuthType != "session" || actor.UserID <= 0 || actor.APIKeyID != 0 || actor.APIKeyAppID != "" ||
		actor.FleetTask != nil || actor.MCPRestricted || op.action == "" {
		return FleetRuntimePacket{}, problem("FORBIDDEN", "Engineer role required")
	}
	all, ids, err := repo.FleetEngineerScope(ctx, actor.UserID, req.NodeID, op.action)
	if err != nil {
		return FleetRuntimePacket{}, err
	}
	grant := FleetEngineerScope{Action: op.action, All: all, StreamIDs: ids}
	if err := grant.authorize(req.Operation, req.Data); err != nil {
		return FleetRuntimePacket{}, err
	}
	actor.ResourceKeys = map[string]struct{}{}
	for _, key := range op.keys {
		actor.ResourceKeys[key] = struct{}{}
	}
	packet, err := PrepareFleetRuntime(contextx.WithSubject(ctx, actor), req)
	packet.EngineerScope = &grant
	return packet, err
}
