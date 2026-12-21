package sourcestream

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type deferredTestRuntime struct {
	*sourceEventTestRuntime
	delivered chan string
}

func (r *deferredTestRuntime) Invoke(_ context.Context, _ int64, _ RuntimeSource, _ Credential, resource string, _ any) (any, error) {
	r.delivered <- resource
	return map[string]any{"receipt": "accepted"}, nil
}

func newDeferredMQTTFixture(t *testing.T) sourceEventFixture {
	t.Helper()
	return newDeferredMQTTFixtureWithDeclaredOutput(t, false)
}

func deferredMQTTSources(declared bool) func(*testing.T, *repo.Store, int64) {
	return func(t *testing.T, store *repo.Store, id int64) {
		programV2SourceFixture(t, store, id)
		def := connectionSource(mqttSource())
		def.Name, def.MQTT.AsyncPublish = "async output", true
		if declared {
			def.MQTT.PublishTopics = []string{"factory/out"}
		}
		document, err := json.Marshal(def)
		require.NoError(t, err)
		resources, err := json.Marshal([]NativeResource{{ID: "mqtt:factory/out", Models: []AccessModel{Subscribe}}})
		require.NoError(t, err)
		if declared {
			resources = []byte(`[]`)
		}
		r := repo.NewSourceStreamRepo(store)
		source, err := r.CreateSource(context.Background(), repo.Source{ID: 8102, Name: def.Name, Protocol: "mqtt", Document: string(document)})
		require.NoError(t, err)
		_, err = r.ChangeSource(context.Background(), source.ID, source.Revision, func(_ *gorm.DB, item *repo.Source) error {
			item.DesiredState, item.Health, item.Resources = "enabled", "healthy", string(resources)
			return nil
		})
		require.NoError(t, err)
	}
}

func newDeferredMQTTFixtureWithDeclaredOutput(t *testing.T, declared bool) sourceEventFixture {
	t.Helper()
	return sourceEventFixtureForProgram(t, deferredMQTTSources(declared), func(collection, _, _ string) StreamDefinition {
		code := fmt.Sprintf(`module.exports=api=>{const source=api.sources.use('points');const mqtt=api.sources.use('mqttout');const target=api.uns.use({collectionId:%q,access:'write'});api.stream.onMessage({id:'collect',source,resourceRefs:['opcua:ns=2;s=temp']},async ctx=>{const p=ctx.input;await target.write({recordId:'point',sample:{value:p.value}});await mqtt.publish('mqtt:factory/out',{value:p.value});});};`, collection)
		def := programV2Definition(code)
		def.ProgramSources = []ProgramSourceBinding{{Alias: "points", SourceID: "8101", ConfigRevision: 1, Resources: []string{"opcua:ns=2;s=temp"}}, {Alias: "mqttout", SourceID: "8102", ConfigRevision: 1, Resources: []string{"mqtt:factory/out"}}}
		return def
	})
}

func TestDeferredMQTTDispatchUsesDeclaredPublishTopic(t *testing.T) {
	fixture := newDeferredMQTTFixtureWithDeclaredOutput(t, true)
	ref := fixture.raw.Plans[0]
	plans, err := fixture.service.Plans(fixture.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	supported, err := CollectorBatchStorageSupported(fixture.ctx, plans[0])
	require.NoError(t, err)
	require.True(t, supported)
	call := streamexec.ProgramCall{ID: 1, Kind: "source.publish", SourceID: "8102", ResourceRef: "mqtt:factory/out", Input: json.RawMessage(`{"value":7}`)}
	dispatch, err := fixture.service.prepareDeferredMQTTDispatch(fixture.ctx, ref.StreamID, ref.VersionID, ref.SourceID, ref.EntryID, call)
	require.NoError(t, err)
	require.Equal(t, call.ResourceRef, dispatch.resource)
	wrong := call
	wrong.ResourceRef = "mqtt:other"
	_, err = fixture.service.prepareDeferredMQTTDispatch(fixture.ctx, ref.StreamID, ref.VersionID, ref.SourceID, ref.EntryID, wrong)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
}

func TestDeferredMQTTDispatchRevalidatesFrozenAuthority(t *testing.T) {
	fixture := newDeferredMQTTFixture(t)
	ref := fixture.raw.Plans[0]
	plans, err := fixture.service.Plans(fixture.ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.True(t, isDeferredMQTTPotentialPlan(plans[0]))
	require.Positive(t, BatchCollectorInputBudget(plans[0]))
	supported, err := CollectorBatchStorageSupported(fixture.ctx, plans[0])
	require.NoError(t, err)
	require.True(t, supported)
	call := streamexec.ProgramCall{ID: 1, Kind: "source.publish", SourceID: "8102", ResourceRef: "mqtt:factory/out", Input: json.RawMessage(`{"value":7}`)}
	prepare := func(ctx context.Context, call streamexec.ProgramCall) (deferredMQTTDispatch, error) {
		return fixture.service.prepareDeferredMQTTDispatch(ctx, ref.StreamID, ref.VersionID, ref.SourceID, ref.EntryID, call)
	}
	r := repo.NewSourceStreamRepo(fixture.store)
	version, err := r.Version(fixture.ctx, ref.StreamID, ref.VersionID)
	require.NoError(t, err)
	manifest, err := version.ProgramV2Manifest()
	require.NoError(t, err)
	sources, err := r.ProgramVersionSources(fixture.ctx, version)
	require.NoError(t, err)
	allowed := deferredMQTTBatchCandidate(version, ref.SourceID, sources)
	require.Len(t, allowed, 1)
	var program StreamDefinition
	require.NoError(t, decodeStoredProgram([]byte(version.Document), &program))
	request := streamexec.ProgramRequest{Code: program.Script.Code, SourceAliases: program.sourceAliases(), EntryID: ref.EntryID, ExpectedManifest: &manifest, DeferredMQTTSources: allowed}
	require.True(t, streamexec.DeferredMQTTEligible(request))
	require.NoError(t, streamexec.ValidateDeferredMQTTPublishes(request, streamexec.ProgramResult{DeferredPublishes: []streamexec.ProgramCall{call}}))
	dispatch, err := prepare(fixture.ctx, call)
	require.NoError(t, err)
	require.EqualValues(t, 8102, dispatch.sourceID)
	require.Equal(t, call.ResourceRef, dispatch.resource)
	require.Zero(t, fixture.runtime.calls.Load(), "authority checks cannot send any messages")
	runtime := &deferredTestRuntime{sourceEventTestRuntime: fixture.runtime, delivered: make(chan string, 1)}
	sender := New(runtime, nil, "")
	defer sender.Close()
	require.True(t, sender.enqueueDeferredMQTT(fixture.ctx, deferredMQTTJob{streamID: ref.StreamID, versionID: ref.VersionID, inputSourceID: ref.SourceID, entryID: ref.EntryID, call: call}))
	select {
	case resource := <-runtime.delivered:
		require.Equal(t, call.ResourceRef, resource)
	case <-time.After(5 * time.Second):
		t.Fatal("background publication was not dispatched")
	}
	wrong := call
	wrong.ResourceRef = "mqtt:other"
	_, err = prepare(fixture.ctx, wrong)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	denied := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{}})
	_, err = prepare(denied, call)
	require.ErrorIs(t, err, ErrForbidden)
	current, err := r.Source(fixture.ctx, 8102)
	require.NoError(t, err)
	_, err = r.ChangeSource(fixture.ctx, current.ID, current.Revision, func(_ *gorm.DB, item *repo.Source) error {
		var definition SourceDefinition
		if err := json.Unmarshal([]byte(item.Document), &definition); err != nil {
			return err
		}
		definition.Endpoint = "mqtt://changed-broker:1883"
		updated, err := json.Marshal(definition)
		item.Document, item.ConfigRevision = string(updated), item.ConfigRevision+1
		return err
	})
	require.NoError(t, err)
	_, err = prepare(fixture.ctx, call)
	require.Error(t, err)
	require.Zero(t, fixture.runtime.calls.Load())
}
