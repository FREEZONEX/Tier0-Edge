package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"backend/internal/contextx"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
	"github.com/google/uuid"
)

// SourceHistory implements the SDK summary contract. "verified" validates the
// immutable redacted revision fingerprint and projection, not an executable
// historical connection. Enterprise deliberately does not persist that config.
func (s *Service) SourceHistory(ctx context.Context, raw []byte) (any, error) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasIdentity(subject) {
		return nil, problem("UNAUTHENTICATED", "workspace identity required")
	}
	if subject.APIKeyAppID != "" || subject.KeyType == "app" || subject.APIKeyUsageType == repo.APIKeyUsageAppData {
		return nil, problem("FORBIDDEN", "App credentials cannot read Source history")
	}
	if subject.AuthType == "apiKey" && contextx.KeyPermissionRank(subject.APIKeyPermission) < 1 {
		return nil, problem("FORBIDDEN", "Source read permission required")
	}
	read := require(ctx, "uns.source") == nil && (!subject.MCPRestricted || mcpaccess.Has(subject, "uns.source"))
	manage := require(ctx, "uns.source.manage") == nil && (!subject.MCPRestricted || mcpaccess.Has(subject, "uns.source.manage"))
	if !read && !manage {
		return nil, problem("FORBIDDEN", "current Source read or management permission required")
	}
	var fields map[string]json.RawMessage
	if Decode(raw, &fields) != nil || fields == nil {
		return nil, invalid("", "JSON object required")
	}
	for _, value := range fields {
		if string(value) == "null" {
			return nil, invalid("", "query fields cannot be null")
		}
	}
	var request struct {
		ID             string `json:"id"`
		BeforeRevision int64  `json:"beforeRevision"`
		Size           *int   `json:"size"`
	}
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	id, numberErr := strconv.ParseInt(request.ID, 10, 64)
	sharedID, uuidErr := uuid.Parse(request.ID)
	numericID := numberErr == nil && id > 0 && strconv.FormatInt(id, 10) == request.ID
	if !numericID && !(uuidErr == nil && sharedID.String() == request.ID) || request.BeforeRevision < 0 {
		return nil, invalid("id/beforeRevision", "positive decimal or canonical shared Source UUID and nonnegative revision required")
	}
	size := 20
	if request.Size != nil {
		size = *request.Size
	}
	if size < 1 || size > 200 {
		return nil, invalid("size", "size must be between 1 and 200")
	}
	page, err := repo.NewSourceHistoryRepo(ctx).History(ctx, request.ID, request.BeforeRevision, size, manage)
	switch {
	case errors.Is(err, repo.ErrNotFound):
		return nil, problem("NOT_FOUND", "Source history is unavailable")
	case errors.Is(err, repo.ErrSourceHistoryForbidden):
		return nil, problem("FORBIDDEN", "deleted Source history requires current management permission")
	case errors.Is(err, repo.ErrSourceHistoryMounted):
		return nil, problem("FORBIDDEN", "read Source history on its owning node")
	case err != nil:
		return nil, problem("TEMPORARILY_UNAVAILABLE", "Source history storage unavailable")
	}
	return page, nil
}
