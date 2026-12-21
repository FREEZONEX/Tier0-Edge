package sourcestream

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/audit"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestDynamicMQTTPublishScope(t *testing.T) {
	s := &Service{}
	ctx := context.Background()
	base := SourceDefinition{Protocol: MQTT, Role: ClientRole, MQTT: &MQTTOptions{}}
	call := streamexec.ProgramCall{Kind: "source.publish", ResourceRef: mqttPublishResource}
	resolve := func(row repo.Source, def SourceDefinition, raw string) (streamexec.ProgramCall, error) {
		c := call
		c.Input = json.RawMessage(raw)
		return s.resolveMQTTPublish(ctx, row, def, c)
	}
	for _, input := range []string{`null`, `{}`, `{"topic":"ok"}`, `{"topic":true,"payload":4}`, `{"topic":"   ","payload":1}`,
		`{"topic":"a/+","payload":1}`, `{"topic":"a/#","payload":1}`, `{"topic":"a\u0000b","payload":1}`, `{"topic":"a","payload":2,"retain":true}`,
		fmt.Sprintf(`{"topic":%q,"payload":1}`, strings.Repeat("中", 682))} {
		_, err := resolve(repo.Source{}, base, input)
		require.ErrorIs(t, err, streamexec.ErrSourceDenied, input)
	}
	input := `{"topic":"line/out","payload":null}`
	c, err := resolve(repo.Source{}, base, input)
	require.NoError(t, err)
	require.Equal(t, "mqtt:line/out", c.ResourceRef)
	require.JSONEq(t, "null", string(c.Input))
	pub := base
	pub.MQTT = &MQTTOptions{PublishTopics: []string{"line/out"}}
	pub.CredentialRef = "managed-client-certificate"
	_, err = resolve(repo.Source{}, pub, input)
	require.NoError(t, err)
	_, err = resolve(repo.Source{}, pub, `{"topic":"line/other","payload":2}`)
	require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	for _, def := range []SourceDefinition{
		{Protocol: OPCUA, Role: ClientRole}, {Protocol: MQTT, Role: ServerRole, MQTT: &MQTTOptions{}},
		{Protocol: MQTT, Role: ClientRole, MQTT: &MQTTOptions{PayloadFormat: "sparkplug-b"}},
		{Protocol: MQTT, Role: ClientRole, MQTT: &MQTTOptions{TopicFilters: []string{"line/#"}}},
		{Protocol: MQTT, Role: ClientRole, MQTT: &MQTTOptions{DeviceIdentity: true}},
	} {
		allowed, err := s.configuredProgramDirectResource(ctx, repo.Source{}, def, mqttPublishResource)
		require.NoError(t, err)
		require.False(t, allowed)
		_, err = resolve(repo.Source{}, def, input)
		require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	}
	for _, topic := range []string{"$SYS/stats", "fleet/v1/cmd"} {
		_, err = resolve(repo.Source{Builtin: repo.LocalBrokerSource}, base, fmt.Sprintf(`{"topic":%q,"payload":1}`, topic))
		require.ErrorIs(t, err, streamexec.ErrSourceDenied)
	}
}

func TestDynamicMQTTPublishFrozenExecution(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.stream.execute", "uns.source", "uns.read", "uns.write")
	r := repo.NewSourceStreamRepo(store)
	stub := &writebackStubRuntime{result: map[string]any{"receipt": "broker-accepted"}}
	svc := New(stub, programV2RealExecutor{}, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(svc.Close)
	require.NoError(t, svc.ConfigureLocalBroker(ctx, "mqtt://127.0.0.1:1883"))
	local, _, err := r.ListSources(ctx, repo.SourceFilter{Search: "Local Broker"})
	require.NoError(t, err)
	require.Len(t, local, 1)
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	external := fmt.Sprintf(`{"name":"External QA MQTT","protocol":"mqtt","role":"client","endpoint":%q,"runtimeLocation":"local","mqtt":{"clientId":"qa","qos":1,"publishTopics":["factory/a","factory/b"]}}`, "mqtts://"+server.Listener.Addr().String())
	remote, err := r.CreateSource(ctx, repo.Source{Name: "External QA MQTT", Protocol: string(MQTT), Document: external})
	require.NoError(t, err)

	certificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	_, err = svc.SaveCredential(ctx, remote.ID, remote.Revision, Credential{Kind: "basic", Username: "test", Secret: "test", Values: map[string]string{"caCertificatePem": certificate}}, "")
	require.NoError(t, err)
	remote, err = r.Source(ctx, remote.ID)
	require.NoError(t, err)

	for _, tc := range []struct{ options, code string }{
		{`"subscriptions":{"factory/input":1}`, "mqttPublishTopicsRequired"},
		{`"payloadFormat":"sparkplug-b"`, "mqttDynamicSource"},
	} {
		name := "Check " + tc.code
		document := fmt.Sprintf(`{"name":%q,"protocol":"mqtt","role":"client","endpoint":"mqtt://broker.invalid","runtimeLocation":"local","mqtt":{"clientId":"qa","qos":1,%s}}`, name, tc.options)
		src, err := r.CreateSource(ctx, repo.Source{Name: name, Protocol: string(MQTT), Document: document})
		require.NoError(t, err)
		program := programV2Definition(fmt.Sprintf(`module.exports = api => {
			const broker = api.sources.use({id:"%d",resources:["mqtt-publish"]});
			api.stream.onRequest({id:"publish"}, ctx => broker.publish("mqtt-publish",ctx.input)); };`, src.ID))
		_, _, err = svc.compileProgramV2(ctx, program, false)
		var configErr *ValidationError
		require.ErrorAs(t, err, &configErr)
		require.Equal(t, &ValidationError{Field: "script.sources.resources", Code: tc.code, SourceID: strconv.FormatInt(src.ID, 10), ResourceRef: mqttPublishResource}, configErr)
	}

	for _, src := range []repo.Source{remote, local[0]} {
		t.Run(src.Name, func(t *testing.T) {
			catalog := "[]"
			require.NoError(t, r.ObserveSource(ctx, src.ID, src.Revision, "healthy", "", &catalog))
			id := strconv.FormatInt(src.ID, 10)
			def := programV2Definition(fmt.Sprintf(`module.exports = api => {
				const broker = api.sources.use({id:%q,resources:["mqtt-publish"]});
				for (const effect of ["read","write"]) {
					const id = effect === "read" ? "inspect" : "publish";
					api.stream.onRequest({id,request:{code:"broker.%s."+id,name:id,contractVersion:"1",inputSchema:{},outputSchema:{},sideEffect:effect,idempotency:effect==="write"?"required":"optional",timeoutMs:1000}}, async ctx => broker.publish("mqtt-publish",ctx.input));
				}
			};`, id, id))
			def.Name = src.Name + " stream"
			raw := programV2Raw(t, def)
			saved, err := svc.saveProgramV2(ctx, 0, 0, def, raw)
			require.NoError(t, err)
			stream, err := r.Stream(ctx, saved["id"].(int64))
			require.NoError(t, err)
			active, err := svc.deployProgramV2(ctx, stream, stream.Revision, 0, def, raw)
			require.NoError(t, err)
			version, err := r.Version(ctx, stream.ID, active["activeVersion"].(int64))
			require.NoError(t, err)
			manifest, err := version.ProgramV2Manifest()
			require.NoError(t, err)
			snapshots, err := version.Sources()
			require.NoError(t, err)
			require.Equal(t, []string{mqttPublishResource}, snapshots[0].DeclaredResources)
			policy, _, err := version.ProgramRequestPolicy("publish")
			require.NoError(t, err)
			require.Len(t, policy.Targets, 1)
			require.Equal(t, mqttPublishResource, policy.Targets[0].ResourceRef)
			require.Equal(t, "publish", policy.Targets[0].Action)
			call := streamexec.ProgramCall{ID: 1, Kind: "source.publish", SourceID: id, ResourceRef: mqttPublishResource, Input: json.RawMessage(`{"topic":"factory/a","payload":{"temp":23.5,"counter":9007199254740993}}`)}
			start := len(stub.invokes)
			preview, err := svc.ProgramV2Host(ctx, manifest, snapshots, "", "publish", nil, true, nil, nil)
			require.NoError(t, err)
			result, err := preview(ctx, call)
			require.NoError(t, err)
			require.Contains(t, string(result), `"resourceRef":"mqtt:factory/a"`)
			readOnly, err := svc.ProgramV2Host(ctx, manifest, snapshots, "", "inspect", nil, true, nil, nil)
			require.NoError(t, err)
			_, err = readOnly(ctx, call)
			require.ErrorIs(t, err, streamexec.ErrSourceDenied)
			require.Len(t, stub.invokes, start)
			run := "dynamic-mqtt-" + id
			require.NoError(t, store.UnsDB().Create(&repo.StreamRun{ID: run, StreamID: stream.ID, VersionID: version.ID, EntryID: "publish", Model: "program", Status: "processing", Summary: "{}", CreatedAt: time.Now().UnixMilli()}).Error)
			host, err := svc.ProgramV2Host(ctx, manifest, snapshots, run, "publish", nil, false, nil, nil)
			require.NoError(t, err)
			_, err = host(ctx, call)
			require.NoError(t, err)
			_, err = host(ctx, call)
			require.NoError(t, err)
			require.Len(t, stub.invokes, start+1)
			got := stub.invokes[start]
			require.Equal(t, "mqtt:factory/a", got.ref)
			require.Equal(t, json.RawMessage(`{"temp":23.5,"counter":9007199254740993}`), got.input)
			if src.Builtin == repo.LocalBrokerSource {
				require.Equal(t, "factory/a", got.def.LocalBrokerPublishTopic)
			} else {
				require.Empty(t, got.def.LocalBrokerPublishTopic)
				config, err := MQTTClientTLS(got.def, Credential{Kind: "basic"})
				require.NoError(t, err)
				conn, err := tls.Dial("tcp", server.Listener.Addr().String(), config)
				require.NoError(t, err)
				require.NoError(t, conn.Close())
			}
			call.Input = json.RawMessage(`{"topic":"factory/b","payload":null}`)
			_, err = host(ctx, call)
			require.ErrorIs(t, err, repo.ErrConflict)
			call.ID++
			call.Input = json.RawMessage(`{"topic":"fleet/v1/command","payload":null}`)
			_, err = host(ctx, call)
			require.ErrorIs(t, err, streamexec.ErrSourceDenied)
			call.ResourceRef = "mqtt:factory/b"
			_, err = host(ctx, call)
			require.ErrorIs(t, err, streamexec.ErrSourceDenied)
			call.ResourceRef = mqttPublishResource
			call.Kind = "source.invoke"
			_, err = host(ctx, call)
			require.ErrorIs(t, err, streamexec.ErrSourceDenied)
			require.Len(t, stub.invokes, start+1)
			var events []repo.OutboxEvent
			require.NoError(t, store.CommonDB().Where("event_type = ?", audit.OutboxEventType).Find(&events).Error)
			var auditCount int
			for _, event := range events {
				body := string(event.Payload)
				if strings.Contains(body, run) {
					require.Contains(t, body, "mqtt:factory/a")
					require.NotContains(t, body, "9007199254740993")
					auditCount++
				}
			}
			require.Equal(t, 1, auditCount)
		})
	}
}
