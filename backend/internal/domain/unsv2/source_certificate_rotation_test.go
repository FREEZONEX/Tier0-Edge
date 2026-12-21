package unsv2

import (
	"context"
	"encoding/json"
	"testing"

	"backend/internal/contextx"

	assert "github.com/stretchr/testify/require"
)

func TestCandidateCertificateOperationsAreLocalSessionOnly(t *testing.T) {
	nativeEdgeTestProduct(t)
	const id = 42
	const revision = 3
	ctx := context.Background()
	localOperator := contextx.Subject{AuthType: "session", UserID: 7, ResourceKeys: map[string]struct{}{
		"uns.source.manage": {}, "uns.source.credentials": {},
	}}
	localCtx := contextx.WithSubject(ctx, localOperator)
	for _, operation := range []string{"sourceCertificateProbeCandidate", "sourceCertificateActivate"} {
		_, err := PrepareFleetRuntime(localCtx, FleetRuntimeRequest{NodeID: "edge", Operation: operation, Data: json.RawMessage(`{}`)})
		assert.Error(t, err, "even local operators cannot forward candidate secrets")

		packet := FleetRuntimePacket{Operation: operation, Data: json.RawMessage(`{}`), Actor: "7/0/", Permissions: []string{"uns.source.manage", "uns.source.credentials"}}
		service := &Service{}
		_, err = service.ExecuteFleetRuntime(ctx, "center", FleetRuntimeTarget(packet), packet)
		assert.Error(t, err, "an otherwise valid signed packet is still rejected on Edge")

		restricted := localOperator
		restricted.AuthType = "apiKey"
		restricted.APIKeyID = 10
		_, err = service.sourceCertificateRotation(contextx.WithSubject(ctx, restricted), operation, id, revision, nil)
		var fault *Fault
		assert.ErrorAs(t, err, &fault)
		assert.Equal(t, "FORBIDDEN", fault.Code)

		restricted = localOperator
		restricted.ResourceKeys = map[string]struct{}{"uns.source.manage": {}}
		_, err = service.sourceCertificateRotation(contextx.WithSubject(ctx, restricted), operation, id, revision, nil)
		assert.ErrorAs(t, err, &fault)
		assert.Equal(t, "FORBIDDEN", fault.Code)
	}
	_, err := PrepareFleetRuntime(localCtx, FleetRuntimeRequest{
		NodeID: "edge", Operation: "sourceCertificateStatus", Data: json.RawMessage(`{"id":"42","expectedRevision":3}`),
	})
	assert.NoError(t, err, "only redacted certificate status is available over Fleet")
}
