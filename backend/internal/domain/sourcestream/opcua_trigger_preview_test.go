package sourcestream

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type triggerPreviewRuntime struct {
	ProtocolRuntime
	discover func(context.Context, int64, RuntimeSource, Credential, string) ([]NativeResource, error)
	poll     func(context.Context, int64, RuntimeSource, func(SourceInput) error) error
}

func (r triggerPreviewRuntime) Discover(ctx context.Context, id int64, source RuntimeSource, credential Credential, parent string) ([]NativeResource, error) {
	return r.discover(ctx, id, source, credential, parent)
}

func (r triggerPreviewRuntime) PollOnce(ctx context.Context, id int64, source RuntimeSource, _ Credential, emit func(SourceInput) error) error {
	return r.poll(ctx, id, source, emit)
}

func TestOPCUATriggerFetchPreview(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read", "uns.stream.execute")
	r := repo.NewSourceStreamRepo(store)
	source := opcuaSource()
	source.OPCUA.NodeIDs = nil
	document, err := json.Marshal(source)
	require.NoError(t, err)
	row, err := r.CreateSource(ctx, repo.Source{ID: 8101, Name: source.Name, Protocol: string(OPCUA), Document: string(document)})
	require.NoError(t, err)
	const node = "ns=2;s=temp"
	const ref = "opcua:" + node
	const uri = "urn:plant"
	desc := NativeResource{ID: ref, Models: []AccessModel{Publish, RequestReply}, Metadata: map[string]any{"nodeClass": 2, "namespaceUri": uri, "nodeId": node}}
	update := func(resources []NativeResource, desired, pin string) {
		t.Helper()
		source.OPCUA.NodeIDs = nil
		if pin != "" {
			source.OPCUA.NodeIDs = []string{pin}
		}
		doc, err := json.Marshal(source)
		require.NoError(t, err)
		observed, err := json.Marshal(resources)
		require.NoError(t, err)
		row, err = r.ChangeSource(ctx, row.ID, row.Revision, func(_ *gorm.DB, item *repo.Source) error {
			item.Document, item.Resources, item.DesiredState = string(doc), string(observed), desired
			return nil
		})
		require.NoError(t, err)
	}
	update([]NativeResource{desc}, "enabled", "")
	reads := 0
	pollNode, pollNamespace := node, "2"
	sample := map[string]any{"nodeId": node, "namespaceUri": uri, "value": 24.75, "recordId": "from-runtime"}
	var live []NativeResource
	probes := 0
	service := New(triggerPreviewRuntime{discover: func(ctx context.Context, id int64, source RuntimeSource, _ Credential, parent string) ([]NativeResource, error) {
		probes++
		require.Equal(t, []string{ref}, source.DiscoverResourceRefs)
		require.Empty(t, parent)
		require.Equal(t, row.ID, id)
		require.Equal(t, row.ConfigRevision, ctx.Value(watchConfigRevisionKey{}))
		return live, nil
	}, poll: func(ctx context.Context, id int64, source RuntimeSource, emit func(SourceInput) error) error {
		reads++
		require.Equal(t, row.ID, id)
		require.Equal(t, row.ConfigRevision, ctx.Value(watchConfigRevisionKey{}))
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), 5*time.Second)
		require.Equal(t, []string{pollNode}, source.OPCUA.NodeIDs)
		require.Equal(t, map[string]string{pollNamespace: uri}, source.WatchNamespaceURIs)
		require.True(t, source.WatchNamespacePinned && source.WatchPointIdentity)
		require.Equal(t, "poll", source.WatchMethod)
		return emit(SourceInput{ResourceRef: "opcua:" + pollNode, Data: sample})
	}}, programV2RealExecutor{}, "")
	t.Cleanup(service.Close)
	binding := ProgramSourceBinding{SourceID: "8101", ConfigRevision: row.ConfigRevision, Acquisition: map[string]json.RawMessage{"pointIdentity": json.RawMessage("true"), "namespaceUris": json.RawMessage(`{"2":"urn:plant"}`), "method": json.RawMessage(`"subscribe"`)}}
	program := func(body string) StreamDefinition {
		def := programV2Definition(fmt.Sprintf(`module.exports=api=>{const src=api.sources.use({id:"8101",resources:[%q]}); api.stream.onMessage({id:"trigger",source:src,resourceRefs:[%q]},async()=>{%s});};`, ref, ref, body))
		def.ProgramSourceBindings = []ProgramSourceBinding{binding}
		return def
	}
	def := program(`return await src.read("opcua:ns=2;s=temp")`)
	test := func(ctx context.Context, def StreamDefinition, phase string) (map[string]any, error) {
		return service.TestEntry(ctx, def, map[string]any{"data": nil}, 0, phase, "trigger")
	}
	view, err := test(ctx, def, "fetch")
	require.NoError(t, err)
	data := view["result"].(streamexec.ProgramResult).Data
	require.JSONEq(t, `{"nodeId":"ns=2;s=temp","namespaceUri":"urn:plant","value":24.75,"recordId":"from-runtime"}`, string(data))
	require.Equal(t, 1, reads)
	_, err = service.EdgeResourceRead(ctx, row.ID, row.ConfigRevision, ref, EdgeResourceReadParams{}, 5000)
	require.Error(t, err, "generic Source preview still requires a direct declaration")
	_, err = test(ctx, def, "input")
	require.Error(t, err)
	_, err = test(programV2ServiceContext("uns.stream.manage", "uns.source", "uns.read"), def, "fetch")
	require.ErrorIs(t, err, ErrForbidden)
	stale := def
	stale.ProgramSourceBindings = []ProgramSourceBinding{binding}
	stale.ProgramSourceBindings[0].ConfigRevision++
	_, err = test(ctx, stale, "fetch")
	require.Error(t, err)
	require.Equal(t, 1, reads)
	request := programV2Definition(`module.exports=api=>{const src=api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});api.stream.onRequest({id:"trigger"},()=>src.read("opcua:ns=2;s=temp"));};`)
	request.ProgramSourceBindings = []ProgramSourceBinding{binding}
	_, err = test(ctx, request, "fetch")
	require.Error(t, err, "a request handler cannot use the trigger's isolated acquisition path")
	require.Equal(t, 1, reads)
	_, err = test(ctx, program(`await src.read("opcua:ns=2;s=temp");return await src.read("opcua:ns=2;s=temp")`), "fetch")
	require.Error(t, err)
	require.Equal(t, 2, reads, "only one live poll even if the handler tries again")
	for _, tc := range []struct {
		name       string
		observed   []NativeResource
		state, pin string
	}{
		{"never discovered", nil, "enabled", ""},
		{"namespace changed", []NativeResource{{ID: ref, Models: desc.Models, Metadata: map[string]any{"nodeId": node, "nodeClass": 2, "namespaceUri": "urn:other"}}}, "enabled", ""},
		{"write only", []NativeResource{{ID: ref, Models: []AccessModel{Subscribe}, Metadata: desc.Metadata}}, "enabled", ""},
		{"outside source allowlist", []NativeResource{desc}, "enabled", "ns=2;s=other"},
		{"source disabled", []NativeResource{desc}, "disabled", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			update(tc.observed, tc.state, tc.pin)
			_, err := test(ctx, def, "fetch")
			require.Error(t, err)
			require.Equal(t, 2, reads)
		})
	}
	update(nil, "enabled", node)
	_, err = test(ctx, def, "fetch")
	require.NoError(t, err, "Source declarations remain usable before discovery")
	require.Equal(t, 3, reads)
	sample["namespaceUri"] = "urn:unexpected"
	_, err = test(ctx, def, "fetch")
	require.Error(t, err)
	pollNode, pollNamespace = "i=2258", "0"
	const canonical = "ns=0;i=2258"
	desc.ID = "opcua:" + canonical
	desc.Metadata["nodeId"] = canonical
	sample["nodeId"], sample["namespaceUri"] = canonical, uri
	update([]NativeResource{desc}, "enabled", "")
	zero := programV2Definition(`module.exports=api=>{const src=api.sources.use({id:"8101",resources:["opcua:i=2258"]});api.stream.onMessage({id:"trigger",source:src,resourceRefs:["opcua:i=2258"]},()=>src.read("opcua:i=2258"));};`)
	binding.Acquisition["namespaceUris"] = json.RawMessage(`{"0":"urn:plant"}`)
	zero.ProgramSourceBindings = []ProgramSourceBinding{binding}
	_, err = test(ctx, zero, "fetch")
	require.NoError(t, err, "a namespace-zero spelling matches the canonical discovered NodeId")
	update(nil, "enabled", "")
	pollNode, pollNamespace = node, "2"
	binding.Acquisition["namespaceUris"] = json.RawMessage(`{"2":"urn:plant"}`)
	sample["nodeId"], sample["namespaceUri"] = node, uri
	manager := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.source.manage")
	initialReads := reads
	require.Zero(t, probes)
	for _, candidate := range []NativeResource{
		{ID: ref, Models: []AccessModel{Subscribe}, Metadata: map[string]any{"nodeId": node, "nodeClass": 2, "namespaceUri": uri}},
		{ID: ref, Models: []AccessModel{Publish}, Metadata: map[string]any{"nodeId": node, "nodeClass": 2, "namespaceUri": "urn:other"}},
	} {
		live = []NativeResource{candidate}
		_, err = test(manager, def, "fetch")
		require.Error(t, err)
		require.Equal(t, initialReads, reads)
	}
	live = []NativeResource{{ID: ref, Models: []AccessModel{Publish}, Metadata: map[string]any{"nodeId": node, "nodeClass": 2, "namespaceUri": uri}}}
	_, err = test(manager, def, "fetch")
	require.NoError(t, err)
	require.Equal(t, 3, probes)
	require.Equal(t, initialReads+1, reads)
}
