package unsv2

import (
	"backend/internal/contextx"
	"context"
	"encoding/json"
)

type privateStreamReceiptKey struct{}

func privateStreamReceiptContext(ctx context.Context) (context.Context, error) {
	sub, ok := contextx.SubjectFrom(ctx)
	if !ok || sub.AuthType != "session" || sub.APIKeyID != 0 || sub.MCPRestricted || sub.FleetTask != nil {
		return nil, problem("FORBIDDEN", "interactive Stream management required")
	}
	return context.WithValue(ctx, privateStreamReceiptKey{}, true), nil
}

// CreatePrivateStream uses the native create operation and its transactional
// runtime receipt, in a namespace not addressable by native HTTP requests.
func (s *Service) CreatePrivateStream(ctx context.Context, key string, document json.RawMessage) (any, error) {
	ctx, err := privateStreamReceiptContext(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(struct {
		Document json.RawMessage `json:"document"`
		Key      string          `json:"idempotencyKey"`
	}{document, key})
	if err != nil {
		return nil, invalid("document", "invalid Stream document")
	}
	return s.Execute(ctx, "streamDocumentCreate", raw)
}

// ConfirmedStreamID only reads an existing private native receipt for this actor.
func (s *Service) ConfirmedStreamID(ctx context.Context, key string) (string, error) {
	ctx, err := privateStreamReceiptContext(ctx)
	if err != nil {
		return "", err
	}
	return confirmedRuntimeCreateID(ctx, key, "streamDocumentCreate")
}
