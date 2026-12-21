package unsv2

import (
	"backend/internal/contextx"
	"backend/internal/repo"
	"context"
	"encoding/json"
)

type privateSourceReceiptKey struct{}

func privateSourceReceiptContext(ctx context.Context) (context.Context, error) {
	sub, ok := contextx.SubjectFrom(ctx)
	if !ok || sub.AuthType != "session" || sub.APIKeyID != 0 || sub.MCPRestricted || sub.FleetTask != nil {
		return nil, problem("FORBIDDEN", "interactive Source management required")
	}
	return context.WithValue(ctx, privateSourceReceiptKey{}, true), nil
}

// CreatePrivateSource uses the native operation with a private receipt identity.
func (s *Service) CreatePrivateSource(ctx context.Context, key string, document, credentials json.RawMessage) (any, error) {
	ctx, err := privateSourceReceiptContext(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(struct {
		Document    json.RawMessage `json:"document"`
		Credentials json.RawMessage `json:"credentials,omitempty"`
		Key         string          `json:"idempotencyKey"`
	}{document, credentials, key})
	if err != nil {
		return nil, invalid("document", "invalid Source document")
	}
	return s.Execute(ctx, "sourceDocumentCreate", raw)
}

// ConfirmedSourceID reads only a committed private Source receipt for this actor.
func (s *Service) ConfirmedSourceID(ctx context.Context, key string) (string, error) {
	ctx, err := privateSourceReceiptContext(ctx)
	if err != nil {
		return "", err
	}
	return confirmedRuntimeCreateID(ctx, key, "sourceDocumentCreate")
}

func confirmedRuntimeCreateID(ctx context.Context, key, operation string) (string, error) {
	op, ok := FindResourceOperation(operation)
	if !ok || !ResourceAllowed(ctx, op) {
		return "", problem("FORBIDDEN", "native management required")
	}
	identity, e := requestIdentity(ctx, key)
	if e != nil {
		return "", e
	}
	var id string
	q := repo.GetUnsConn(ctx).WithContext(ctx).Raw("SELECT data->'value'->>'id' FROM public.uns_meta WHERE kind='task' AND id=? AND data->>'type'='apiRuntimeReceipt' AND data->>'operation'=? AND data->>'status'='completed' AND data->'value'->>'id' ~ '^[1-9][0-9]*$'", "api-runtime-"+identity, operation).Scan(&id)
	return id, q.Error
}
