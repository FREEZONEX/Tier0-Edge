package unslineage

import (
	"encoding/json"
	"testing"

	"backend/internal/openlineage"

	"github.com/stretchr/testify/require"
)

func snapshot() Snapshot {
	var signalRecord, signalSample Schema
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{"name":{"type":"string","description":"测点名"},"unit":{"type":"string"},
		"limits":{"type":"object","properties":{"max":{"type":"number","unit":"°C"}}},"tags":{"type":"array","items":{"type":"string"}}},
		"required":["name"]}`), &signalRecord)
	_ = json.Unmarshal([]byte(`{"type":"object","properties":{"value":{"type":"number","unit":"°C"},"count":{"type":"integer","format":"int32"},
		"state":{"type":"string","enum":["run","stop"]},"at":{"type":"string","format":"date-time"},"raw":{"type":"object"}}}`), &signalSample)
	return Snapshot{
		Namespace:   "tier0://factory-a",
		CatalogName: "factory-a",
		Directories: map[string]Directory{"d1": {Name: "车间"}, "d2": {Name: "产线", ParentID: "d1"}},
		Collections: map[string]Collection{
			"c_signal":  {ID: "c_signal", Name: "温度测点", ParentID: "d2", RecordSchema: &signalRecord, SampleSchema: &signalSample, Revision: 3},
			"c_station": {ID: "c_station", Name: "工位", RecordSchema: &Schema{Type: "object", Properties: map[string]*Schema{"code": {Type: "string"}}}},
		},
		Topics: []Topic{{ID: "t2", Name: "温度看板", ParentID: "d1", CollectionID: "c_signal"}},
		Sources: []Source{
			{ID: "8800101001", Name: "MES MQTT", Protocol: "mqtt", Role: "client", Endpoint: "mqtt://user:pw@Gateway.example:1883",
				Bindings: []Binding{{InstanceID: "bind-turning", Name: "车削温度", StreamID: "8800103001", StreamRelease: 1,
					ResourceRefs: []string{"mqtt:factory/turning/temp"}, CollectionID: "c_signal", RecordID: "turning-temp", SampleEnabled: true}}},
			{ID: "8800101002", Name: "PLC", Protocol: "opcua", Endpoint: "opc.tcp://10.0.0.5:4840/server"},
			{ID: "8800101004", Name: "Broker", Protocol: "mqtt", Role: "server", Endpoint: "mqtt://managed",
				Bindings: []Binding{{InstanceID: "inbound", ResourceRefs: []string{"mqtt:devices/#"}, CollectionID: "c_station"}}},
			{ID: "8800101003", Name: "ERP", Protocol: "http-api", Endpoint: "https://erp.example/api/v2",
				Bindings: []Binding{{InstanceID: "orders", HTTPPath: "/orders", CollectionID: "c_station"},
					{InstanceID: "gone", CollectionID: "c_missing"}}},
		},
		Programs: []Program{{StreamID: "9001", Name: "汇总", VersionID: "77",
			Sources:     []ProgramSource{{SourceID: "8800101002", Resources: []string{"opcua:ns=2;s=Temp", "opcua:ns=2;s=Speed"}}},
			Collections: []ProgramCollection{{CollectionID: "c_station", Read: true}, {CollectionID: "c_signal", Write: true, Read: true}, {CollectionID: "c_cloud", Write: true, CenterID: "Center-1"}}}},
		Apps: []App{
			{ID: "app_dashboard", Name: "看板", Grants: []Grant{{CollectionID: "c_signal", Alias: "signals", Permissions: []string{"sample:read", "record:read"}},
				{CollectionID: "c_station", Alias: "stations", Permissions: []string{"record:write"}}}},
			{ID: "app_empty", Name: "空", Grants: []Grant{{CollectionID: "c_missing", Permissions: []string{"record:read"}}}},
		},
		IncludeApps: true,
	}
}

func byName(jobs []openlineage.JobSpec) map[string]openlineage.JobSpec {
	out := map[string]openlineage.JobSpec{}
	for _, job := range jobs {
		out[job.Name] = job
	}
	return out
}

func names(datasets []openlineage.DatasetSpec) []string {
	out := []string{}
	for _, dataset := range datasets {
		out = append(out, dataset.Namespace+" "+dataset.Name)
	}
	return out
}

func TestDeriveJobs(t *testing.T) {
	jobs := Derive(snapshot())
	require.Equal(t, []string{"apps/app_dashboard", "sources/8800101001/bindings/bind-turning", "sources/8800101003/bindings/orders", "sources/8800101004/bindings/inbound", "streams/9001"},
		func() []string {
			out := []string{}
			for _, job := range jobs {
				out = append(out, job.Name)
			}
			return out
		}(), "unknown collections and empty apps are skipped; output is sorted")
	all := byName(jobs)

	binding := all["sources/8800101001/bindings/bind-turning"]
	require.Equal(t, JobSourceBinding, binding.JobType)
	require.Equal(t, openlineage.ProcessingStreaming, binding.ProcessingType)
	require.Equal(t, []string{"mqtt://gateway.example:1883 factory/turning/temp"}, names(binding.Inputs), "credentials and case are dropped from the namespace")
	require.Equal(t, []string{"tier0://factory-a collections/c_signal"}, names(binding.Outputs))
	require.Equal(t, map[string]any{"collectionId": "c_signal", "recordId": "turning-temp", "samples": true}, binding.Outputs[0].OutputFacets["target"])
	require.Equal(t, "8800103001", binding.Facets["stream"]["streamId"])

	http := all["sources/8800101003/bindings/orders"]
	require.Equal(t, []string{"https://erp.example api/v2/orders"}, names(http.Inputs), "HTTP channels keep the Source base path")

	program := all["streams/9001"]
	require.Equal(t, []string{"opc.tcp://10.0.0.5:4840 sources/8800101002", "tier0://factory-a collections/c_signal", "tier0://factory-a collections/c_station"}, names(program.Inputs))
	require.Equal(t, []string{"tier0-center://center-1 collections/c_cloud", "tier0://factory-a collections/c_signal"}, names(program.Outputs))
	require.Equal(t, []string{"mqtt://factory-a devices/#"}, names(all["sources/8800101004/bindings/inbound"].Inputs), "a managed broker is named after this instance")
	require.Equal(t, "DEVICE_POINTS", program.Inputs[0].SubType)
	require.Equal(t, []string{"ns=2;s=Speed", "ns=2;s=Temp"}, []string{program.Inputs[0].Fields[0].Name, program.Inputs[0].Fields[1].Name}, "device points are fields")

	app := all["apps/app_dashboard"]
	require.Equal(t, openlineage.ProcessingService, app.ProcessingType)
	require.Equal(t, []string{"tier0://factory-a collections/c_signal"}, names(app.Inputs))
	require.Equal(t, []string{"tier0://factory-a collections/c_station"}, names(app.Outputs))
	require.Equal(t, "grants", app.Facets["app"]["basis"])
}

func TestCollectionDataset(t *testing.T) {
	jobs := byName(Derive(snapshot()))
	dataset := jobs["sources/8800101001/bindings/bind-turning"].Outputs[0]
	require.Equal(t, "TABLE", dataset.Type)
	require.Equal(t, []openlineage.Identifier{
		{Namespace: "tier0://factory-a", Name: "namespace/车间/产线/温度测点", Type: "UNS_PATH"},
		{Namespace: "tier0://factory-a", Name: "namespace/车间/温度看板", Type: "UNS_TOPIC"},
	}, dataset.Symlinks)
	types := map[string]string{}
	for _, field := range dataset.Fields {
		types[field.Name] = field.Type
	}
	require.Equal(t, map[string]string{"id": "string", "name": "string", "unit": "string", "limits": "struct", "tags": "array<string>", "samples": "array"}, types)
	samples := dataset.Fields[len(dataset.Fields)-1]
	sampleTypes := map[string]string{}
	for _, field := range samples.Fields {
		sampleTypes[field.Name] = field.Type
	}
	require.Equal(t, map[string]string{"time": "timestamp", "quality": "long", "value": "double", "count": "int", "state": "string", "at": "timestamp", "raw": "json"}, sampleTypes)
	for _, field := range samples.Fields {
		if field.Name == "state" {
			require.Equal(t, "values: run, stop", field.Description)
		}
		if field.Name == "value" {
			require.Equal(t, "unit: °C", field.Description)
		}
	}
	for _, field := range dataset.Fields {
		if field.Name == "name" {
			require.Equal(t, "测点名; required", field.Description)
		}
		if field.Name == "limits" {
			require.Equal(t, []openlineage.SchemaField{{Name: "max", Type: "double", Description: "unit: °C"}}, field.Fields)
		}
	}
}

func TestAppsCanBeExcluded(t *testing.T) {
	s := snapshot()
	s.IncludeApps = false
	_, ok := byName(Derive(s))["apps/app_dashboard"]
	require.False(t, ok)
}

func TestDeriveIsDeterministic(t *testing.T) {
	first := Derive(snapshot())
	for i := 0; i < 20; i++ {
		next := Derive(snapshot())
		for j := range first {
			require.Equal(t, openlineage.Fingerprint("s", first[j]), openlineage.Fingerprint("s", next[j]), first[j].Name)
		}
	}
}

func TestEndpointNamespaceFallbacks(t *testing.T) {
	namespace, base := endpointNamespace(Source{ID: "1", Protocol: "modbus-tcp", Endpoint: "192.168.1.9:502"}, "x")
	require.Equal(t, "modbus-tcp://192.168.1.9:502", namespace)
	require.Empty(t, base)
	namespace, _ = endpointNamespace(Source{ID: "2", Protocol: "usb-hid", Endpoint: ""}, "x")
	require.Equal(t, "tier0-source://2", namespace)
}
