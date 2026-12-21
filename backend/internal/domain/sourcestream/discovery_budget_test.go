package sourcestream_test

import (
	"context"
	"testing"
	"time"

	"backend/internal/contextx"
	domain "backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

type discoveryBudgetFixture struct {
	protocolFixture
	deadline       time.Time
	refs           []string
	configRevision int64
	selectionOnly  bool
}

func (f *discoveryBudgetFixture) Discover(ctx context.Context, id int64, source domain.RuntimeSource, credential domain.Credential, parent string) ([]domain.NativeResource, error) {
	f.deadline, _ = ctx.Deadline()
	f.refs = source.DiscoverResourceRefs
	f.selectionOnly = source.DiscoverSelection
	f.configRevision = domain.WatchConfigRevision(ctx)
	return f.protocolFixture.Discover(ctx, id, source, credential, parent)
}

func TestOPCUADiscoveryUsesStreamConnectionRevision(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}}})
	runtime := &discoveryBudgetFixture{}
	service := domain.New(runtime, nil, "")
	def := domain.SourceDefinition{Name: "gateway", Protocol: domain.OPCUA, Endpoint: "opc.tcp://fixture:4840", RuntimeLocation: "local", OPCUA: &domain.OPCUAConnection{SecurityMode: "None", SecurityPolicy: "None"}}
	source, err := service.CreateSource(ctx, def, 0)
	require.NoError(t, err)
	id, revision := source["id"].(int64), source["revision"].(int64)
	configRevision := source["configRevision"].(int64)
	def.Name = "renamed gateway"
	updated, err := service.UpdateSource(ctx, id, revision, def, "")
	require.NoError(t, err)
	current := updated["revision"].(int64)
	require.NotEqual(t, current, configRevision)
	_, err = service.Discover(ctx, id, revision, "opcua:i=85")
	require.ErrorIs(t, err, repo.ErrConflict)
	_, err = service.Discover(ctx, id, current, "opcua:i=85")
	require.NoError(t, err)
	require.Equal(t, configRevision, runtime.configRevision)
}

func TestServiceDiscoveryBudgetsPreserveCallerDeadline(t *testing.T) {
	definitions := []struct {
		definition domain.SourceDefinition
		budget     time.Duration
	}{
		{domain.SourceDefinition{Name: "mqtt", Protocol: domain.MQTT, Endpoint: "mqtt://fixture:1883", RuntimeLocation: "local", MQTT: &domain.MQTTConnection{ClientID: "discovery-budget"}}, 10 * time.Second},
		{domain.SourceDefinition{Name: "opcua", Protocol: domain.OPCUA, Endpoint: "opc.tcp://fixture:4840", RuntimeLocation: "local", OPCUA: &domain.OPCUAConnection{SecurityMode: "None", SecurityPolicy: "None"}}, 35 * time.Second},
		{domain.SourceDefinition{Name: "modbus", Protocol: domain.ModbusTCP, Endpoint: "tcp://fixture:502", RuntimeLocation: "local", Modbus: &domain.ModbusConnection{UnitID: 1}}, 10 * time.Second},
	}
	for _, item := range definitions {
		t.Run(item.definition.Name, func(t *testing.T) {
			testkit.NewTestDB(t)
			ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}}})
			runtime := &discoveryBudgetFixture{}
			service := domain.New(runtime, nil, "")
			source, err := service.CreateSource(ctx, item.definition, 0)
			require.NoError(t, err)
			id := source["id"].(int64)
			revision := source["revision"].(int64)
			started := time.Now()
			_, err = service.Discover(ctx, id, revision, "")
			require.NoError(t, err)
			require.WithinDuration(t, started.Add(item.budget), runtime.deadline, time.Second)

			ref := "opcua:ns=2;s=T"
			_, err = service.Discover(ctx, id, revision, "", ref)
			if item.definition.Protocol == domain.OPCUA {
				require.NoError(t, err)
				require.Equal(t, []string{ref}, runtime.refs)
				_, err = service.Discover(ctx, id, revision, "opcua:i=85", ref)
				require.Error(t, err)
				_, err = service.Discover(ctx, id, revision, "", ref, ref)
				require.Error(t, err)
			} else {
				require.Error(t, err)
			}
			// A shorter caller deadline remains authoritative for every protocol.
			parentDeadline := time.Now().Add(2 * time.Second)
			limited, cancel := context.WithDeadline(ctx, parentDeadline)
			defer cancel()
			_, err = service.Discover(limited, id, revision, "")
			require.NoError(t, err)
			require.Equal(t, parentDeadline, runtime.deadline)
		})
	}
}

func TestSelectionBrowsePreservesDetailedResourceSnapshot(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.source": {}}})
	runtime := &discoveryBudgetFixture{}
	service := domain.New(runtime, nil, "")
	defer service.Close()
	def := domain.SourceDefinition{Name: "Browse", Protocol: domain.OPCUA, Endpoint: "opc.tcp://fixture:4840", RuntimeLocation: "local", OPCUA: &domain.OPCUAConnection{SecurityMode: "None", SecurityPolicy: "None"}}
	source, err := service.CreateSource(ctx, def, 0)
	require.NoError(t, err)
	id, rev := source["id"].(int64), source["revision"].(int64)
	runtime.resources = []domain.NativeResource{{ID: "opcua:ns=1;s=T", Name: "Temperature", Metadata: map[string]any{"dataType": "i=11"}}}
	_, err = service.Discover(ctx, id, rev, "")
	require.NoError(t, err)
	saved, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	require.NoError(t, err)
	before := saved.Resources
	runtime.resources[0].Metadata = map[string]any{"selectionOnly": true}
	page, err := service.DiscoverSelection(ctx, id, rev, "opcua:i=85")
	require.NoError(t, err)
	require.True(t, runtime.selectionOnly)
	require.Equal(t, 1, page["total"])
	saved, err = repo.NewSourceStreamRepo(ctx).Source(ctx, id)
	require.NoError(t, err)
	require.Equal(t, before, saved.Resources)
}
