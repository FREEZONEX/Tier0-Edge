package unsv2

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/testkit"

	testrequire "github.com/stretchr/testify/require"
)

func TestFleetStreamReleaseStatusUsesOriginalActorAndCenter(t *testing.T) {
	nativeEdgeTestProduct(t)
	testkit.NewTestDB(t)
	service := &Service{}
	ctx := context.Background()
	const center = "center-installation-id"
	const key = "release-step-key"
	raw := json.RawMessage(`{"id":"98123","idempotencyKey":"release-step-key"}`)
	resourceKeys := map[string]struct{}{"uns.stream.manage": {}}
	admin := contextx.Subject{AuthType: "session", UserID: 24, ResourceKeys: resourceKeys}
	packet, err := PrepareFleetRuntime(contextx.WithSubject(ctx, admin), FleetRuntimeRequest{Operation: StreamReleaseStatusGet, Data: raw})
	testrequire.NoError(t, err)
	target := FleetRuntimeTarget(packet)
	signed := contextx.Subject{AuthType: "fleetTask", FleetTask: &contextx.FleetTaskSubject{NodeID: center, GrantID: packet.Actor, Scope: "runtime.execute", ResourceID: target}, ResourceKeys: resourceKeys}
	identity, err := requestIdentity(contextx.WithSubject(ctx, signed), key)
	testrequire.NoError(t, err)
	testrequire.NoError(t, repo.GetUnsConn(ctx).Create(&repo.StreamReleaseIntent{
		Identity: identity, Digest: strings.Repeat("a", 64), StreamID: 98123, VersionID: 100, StagedRevision: 12,
		StagedAt: 1000, ActivatedRevision: 13, ActivatedAt: 2000,
	}).Error)

	status, err := service.ExecuteFleetRuntime(ctx, center, target, packet)
	testrequire.NoError(t, err)
	serialized, err := json.Marshal(status)
	testrequire.NoError(t, err)
	var observed repo.StreamReleaseStatus
	testrequire.NoError(t, json.Unmarshal(serialized, &observed))
	testrequire.Equal(t, "activated", observed.State)
	testrequire.Equal(t, int64(13), observed.ActivatedRevision)
	testrequire.NotContains(t, string(serialized), identity)
	testrequire.NotContains(t, string(serialized), strings.Repeat("a", 64))

	unknown, err := service.ExecuteFleetRuntime(ctx, "another-center", target, packet)
	testrequire.NoError(t, err)
	testrequire.Equal(t, map[string]string{"state": "unknown"}, unknown)
	differentActor := packet
	differentActor.Actor = "25/0/"
	unknown, err = service.ExecuteFleetRuntime(ctx, center, FleetRuntimeTarget(differentActor), differentActor)
	testrequire.NoError(t, err)
	testrequire.Equal(t, map[string]string{"state": "unknown"}, unknown)

	noPermission := packet
	noPermission.Permissions = []string{"uns.stream"}
	_, err = service.ExecuteFleetRuntime(ctx, center, FleetRuntimeTarget(noPermission), noPermission)
	var fault *Fault
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)

	tampered := packet
	tampered.Data = json.RawMessage(`{"id":"98124","idempotencyKey":"release-step-key"}`)
	_, err = service.ExecuteFleetRuntime(ctx, center, target, tampered)
	testrequire.ErrorAs(t, err, &fault)
	testrequire.Equal(t, "FORBIDDEN", fault.Code)
}
