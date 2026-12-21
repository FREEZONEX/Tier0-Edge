package cluster

import (
	"context"
	"encoding/json"
	"unicode/utf8"

	"backend/internal/contextx"
	"backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
)

// DiscoverCloudEdges projects the center's existing Fleet directory. The Agent
// status describes directory presence, not trust or Backend readiness: native
// calls still require the registered collaboration identity in CallFleetNode.
func (s *Service) DiscoverCloudEdges(ctx context.Context, raw []byte) (any, error) {
	if !license.Default().IsHost() {
		return nil, &unsv2.Fault{Code: "UNSUPPORTED_CAPABILITY", Message: "Edge discovery requires a licensed Fleet center"}
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !cloudEdgeDiscoveryAccess(subject) {
		return nil, &unsv2.Fault{Code: "FORBIDDEN", Message: "Edge discovery requires current Fleet directory and UNS read permission"}
	}
	query, err := cloudEdgeDiscoveryQuery(raw)
	if err != nil {
		return nil, err
	}
	if s == nil || s.fleetRepo == nil {
		return nil, &unsv2.Fault{Code: "TEMPORARILY_UNAVAILABLE", Message: "Fleet directory unavailable"}
	}
	rows, total, err := s.fleetRepo.ListNodeViews(ctx, query)
	if err != nil {
		return nil, &unsv2.Fault{Code: "TEMPORARILY_UNAVAILABLE", Message: "Fleet directory unavailable"}
	}
	list := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		list = append(list, cloudEdgeDirectoryItem(row))
	}
	return map[string]any{"list": list, "total": total, "page": query.Page, "size": query.Size}, nil
}

// Keep the existing Fleet member, App and MCP boundaries in addition to the
// narrower Cloud UNS permission. Directory reads do not confer node access.
func cloudEdgeDiscoveryAccess(subject contextx.Subject) bool {
	if !contextx.HasIdentity(subject) || subject.UserID <= 0 || subject.APIKeyAppID != "" || subject.APIKeyUsageType == repo.APIKeyUsageAppData || subject.KeyType == "app" {
		return false
	}
	if !contextx.HasResource(subject, "uns.read") || !contextx.HasResource(subject, "cluster.edge.manage") {
		return false
	}
	return !subject.MCPRestricted || mcpaccess.Has(subject, "uns.read") && mcpaccess.Has(subject, "fleet.manage")
}

func cloudEdgeDiscoveryQuery(raw []byte) (repo.FleetNodeListFilter, error) {
	invalid := func() (repo.FleetNodeListFilter, error) {
		return repo.FleetNodeListFilter{}, &unsv2.Fault{Code: "INVALID_REQUEST", Message: "Invalid Edge directory query"}
	}
	var fields map[string]json.RawMessage
	if err := unsv2.Decode(raw, &fields); err != nil || fields == nil {
		return invalid()
	}
	for _, value := range fields {
		if string(value) == "null" {
			return invalid()
		}
	}
	var input struct {
		Page    *int   `json:"page"`
		Size    *int   `json:"size"`
		Keyword string `json:"keyword"`
		Status  string `json:"status"`
	}
	if err := unsv2.Decode(raw, &input); err != nil {
		return invalid()
	}
	query := repo.FleetNodeListFilter{Page: 1, Size: 20, Keyword: input.Keyword, Status: input.Status}
	if input.Page != nil {
		query.Page = *input.Page
	}
	if input.Size != nil {
		query.Size = *input.Size
	}
	if query.Page < 1 || query.Page > 1000000 || query.Size < 1 || query.Size > 100 || utf8.RuneCountInString(query.Keyword) > 128 {
		return invalid()
	}
	if _, supplied := fields["status"]; supplied && query.Status != repo.FleetNodeStatusUnjoined && query.Status != repo.FleetNodeStatusOnline && query.Status != repo.FleetNodeStatusOffline {
		return invalid()
	}
	return query, nil
}

func cloudEdgeDirectoryItem(row repo.FleetNodeView) map[string]any {
	return map[string]any{
		"fleetNodeId": row.FleetNodeID, "name": row.Name, "description": row.Description,
		"status": row.Status, "lastOnlineAt": row.LastOnlineAt, "lastOfflineAt": row.LastOfflineAt,
	}
}
