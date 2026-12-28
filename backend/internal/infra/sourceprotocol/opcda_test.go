package sourceprotocol

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol/opcdaruntime"
)

type opcdaTestManager struct {
	calls     int
	ids       []string
	branch    string
	writeIDs  []string
	writeVals []any
	failed    map[string]int32
	nilValues map[string]bool
	values    map[string]any
}

func (m *opcdaTestManager) Read(_ context.Context, _ int64, _ opcdaruntime.Config, ids []string) ([]opcdaruntime.Reading, error) {
	m.calls++
	m.ids = append([]string(nil), ids...)
	readings := make([]opcdaruntime.Reading, len(ids))
	for i, id := range ids {
		hr := m.failed[id]
		value := any(42)
		if configured, ok := m.values[id]; ok {
			value = configured
		}
		quality := uint16(192)
		if m.nilValues[id] {
			value, quality = nil, 64
		}
		readings[i] = opcdaruntime.NewReading(id, value, quality, time.Unix(1700000000, 0).UTC(), hr)
	}
	return readings, nil
}
func (m *opcdaTestManager) Browse(_ context.Context, _ int64, _ opcdaruntime.Config, branch, _ string) ([]opcdaruntime.BrowseNode, error) {
	m.branch = branch
	return []opcdaruntime.BrowseNode{
		{Name: "Plant", ItemID: "Plant", HasChildren: true},
		{Name: "Reactor1", ItemID: "Plant.Reactor1", HasChildren: true, IsItem: true},
	}, nil
}
func (m *opcdaTestManager) Write(_ context.Context, _ int64, _ opcdaruntime.Config, ids []string, values []any) ([]opcdaruntime.WriteResult, error) {
	m.writeIDs = append([]string(nil), ids...)
	m.writeVals = append([]any(nil), values...)
	return []opcdaruntime.WriteResult{{ItemID: ids[0], HRESULT: 0}}, nil
}
func (*opcdaTestManager) Release(int64) {}
func (*opcdaTestManager) Close()        {}

func TestOPCDARuntimeRoutesAndPreservesReading(t *testing.T) {
	manager := &opcdaTestManager{}
	runtime := NewFieldbusRuntime(&opcdaHandler{manager: manager})
	defer runtime.Close()
	body := wireRequest{SourceID: 1, Definition: sourcestream.SourceDefinition{
		Name: "test", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local", CredentialRef: "credential",
		OPCDA: &sourcestream.OPCDAOptions{CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001", ItemIDs: []string{"Random.Int4"}},
	}, Credential: sourcestream.Credential{Kind: "basic", Username: "test", Secret: "secret"}, ResourceRef: "opcda:Random.Int4", Input: map[string]any{"operation": "read"}}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(raw)))
	var response struct {
		Data struct {
			Value           int    `json:"value"`
			Quality         int    `json:"qualityWord"`
			SourceTimestamp string `json:"sourceTimestamp"`
			SampleTime      int64  `json:"sampleTime"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error != "" || response.Data.Value != 42 || response.Data.Quality != 192 || response.Data.SourceTimestamp != "2023-11-14T22:13:20Z" || response.Data.SampleTime != 1700000000000 || manager.calls != 1 {
		t.Fatalf("unexpected response: %+v; calls=%d", response, manager.calls)
	}
	body.ResourceRef = "opcda:not-declared"
	raw, _ = json.Marshal(body)
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(raw)))
	if manager.calls != 1 {
		t.Fatal("undeclared point reached the device")
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.Error == "" {
		t.Fatalf("expected undeclared point failure: %s", recorder.Body.String())
	}
}

func TestOPCDABrowseAndWriteGuards(t *testing.T) {
	manager := &opcdaTestManager{}
	runtime := NewFieldbusRuntime(&opcdaHandler{manager: manager})
	defer runtime.Close()
	definition := sourcestream.SourceDefinition{
		Name: "test", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local", CredentialRef: "credential",
		OPCDA: &sourcestream.OPCDAOptions{
			CLSID:   "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001",
			ItemIDs: []string{"Plant.Reactor1.Pressure"}, WritableItemIDs: []string{"Plant.Reactor1.Pressure"},
		},
	}
	credential := sourcestream.Credential{Kind: "basic", Username: "test", Secret: "secret"}
	discover := wireRequest{SourceID: 1, Definition: definition, Credential: credential, Parent: "opcda:Plant"}
	raw, _ := json.Marshal(discover)
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/discover", bytes.NewReader(raw)))
	var listed struct {
		Data  []sourcestream.NativeResource `json:"data"`
		Error string                        `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &listed); err != nil || listed.Error != "" || manager.branch != "Plant" ||
		len(listed.Data) != 2 || listed.Data[0].ID != "opcda:Plant" || listed.Data[0].Metadata["browsable"] != true || len(listed.Data[0].Models) != 0 {
		t.Fatalf("unexpected browse response: %s (branch=%q)", recorder.Body.String(), manager.branch)
	}
	dual := listed.Data[1]
	if dual.ID != "opcda:Plant.Reactor1" || dual.Metadata["browsable"] != true || dual.Metadata["isItem"] != true ||
		dual.Metadata["writable"] != false || !reflect.DeepEqual(dual.Models, []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}) {
		t.Fatalf("dual-role point must be browsable and selectable without granting write access: %+v", dual)
	}
	list := wireRequest{SourceID: 1, Definition: definition, Credential: credential}
	raw, _ = json.Marshal(list)
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/discover", bytes.NewReader(raw)))
	var declared struct {
		Data  []sourcestream.NativeResource `json:"data"`
		Error string                        `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &declared); err != nil || declared.Error != "" || len(declared.Data) != 1 || declared.Data[0].Metadata["writable"] != true {
		t.Fatalf("unexpected declared resources: %s", recorder.Body.String())
	}
	write := wireRequest{
		SourceID: 1, Definition: definition, Credential: credential, ResourceRef: "opcda:Plant.Reactor1.Pressure",
		Input: map[string]any{"operation": "write", "value": float64(42.5), "valueType": "r8"},
	}
	undeclared := write
	undeclared.ResourceRef = dual.ID
	raw, _ = json.Marshal(undeclared)
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(raw)))
	if len(manager.writeIDs) != 0 || !bytes.Contains(recorder.Body.Bytes(), []byte(`"error"`)) {
		t.Fatalf("browsed point gained write access: %s", recorder.Body.String())
	}
	raw, _ = json.Marshal(write)
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(raw)))
	var receipt struct {
		Data struct {
			Receipt string `json:"receipt"`
			HRESULT int32  `json:"hresult"`
		} `json:"data"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &receipt); err != nil || receipt.Error != "" || receipt.Data.Receipt != "operation-accepted" || receipt.Data.HRESULT != 0 || len(manager.writeIDs) != 1 || manager.writeIDs[0] != "Plant.Reactor1.Pressure" || manager.writeVals[0] != opcdaruntime.R8Value(42.5) {
		t.Fatalf("unexpected write response: %s", recorder.Body.String())
	}
	definition.OPCDA.WritableItemIDs = nil
	write.Definition = definition
	raw, _ = json.Marshal(write)
	before := len(manager.writeIDs)
	recorder = httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(raw)))
	if len(manager.writeIDs) != before || recorder.Body.Len() == 0 || !bytes.Contains(recorder.Body.Bytes(), []byte(`"error"`)) {
		t.Fatalf("read-only item reached write: %s", recorder.Body.String())
	}
}

func TestOPCDAProbeValidatesEveryDeclaredPointInAnyOrder(t *testing.T) {
	definition := sourcestream.SourceDefinition{
		Name: "test", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local", CredentialRef: "credential",
		OPCDA: &sourcestream.OPCDAOptions{
			CLSID:   "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001",
			ItemIDs: []string{"Random.Int4", "QA_OPCDA_1217.NoSuchItem"},
		},
	}
	request := wireRequest{
		SourceID: 1, Definition: definition, Credential: sourcestream.Credential{Kind: "basic", Username: "test", Secret: "secret"},
	}
	for _, order := range [][]string{
		{"Random.Int4", "QA_OPCDA_1217.NoSuchItem"},
		{"QA_OPCDA_1217.NoSuchItem", "Random.Int4"},
	} {
		t.Run(strings.Join(order, ","), func(t *testing.T) {
			manager := &opcdaTestManager{failed: map[string]int32{"QA_OPCDA_1217.NoSuchItem": -1073479673}}
			handler := &opcdaHandler{manager: manager}
			request.Definition.OPCDA.ItemIDs = order
			err := handler.Probe(context.Background(), request)
			if err == nil {
				t.Fatal("probe accepted a group containing an unreadable point")
			}
			detail := sourcestream.NativeErrorInfo(err)
			if detail == nil || detail.Code != "SOURCE_POINT_READ_FAILED" || !strings.Contains(detail.Message, "QA_OPCDA_1217.NoSuchItem") ||
				!strings.Contains(detail.Message, "HRESULT 0xC0040007") || !strings.Contains(detail.Message, "1 readable") {
				t.Fatalf("unexpected probe diagnostic: %+v", detail)
			}
			if len(manager.ids) != len(order) {
				t.Fatalf("probe read %v, expected every point in order %v", manager.ids, order)
			}
		})
	}

	nilManager := &opcdaTestManager{nilValues: map[string]bool{"QA_OPCDA_1217.NoSuchItem": true}}
	nilHandler := &opcdaHandler{manager: nilManager}
	request.Definition.OPCDA.ItemIDs = []string{"Random.Int4", "QA_OPCDA_1217.NoSuchItem"}
	if err := nilHandler.Probe(context.Background(), request); err == nil {
		t.Fatal("probe accepted an item without a usable value")
	} else if detail := sourcestream.NativeErrorInfo(err); detail == nil ||
		detail.Code != "SOURCE_POINT_READ_FAILED" || !strings.Contains(detail.Message, "no value (quality uncertain, word 64)") {
		t.Fatalf("unexpected nil-value probe diagnostic: %+v", detail)
	}

	manager := &opcdaTestManager{}
	handler := &opcdaHandler{manager: manager}
	request.Definition.OPCDA.ItemIDs = []string{"Random.Int4", "Bucket Brigade.Int4"}
	if err := handler.Probe(context.Background(), request); err != nil {
		t.Fatalf("valid point group failed: %v", err)
	}
}

func TestOPCDAProbeDiagnosticSurvivesRemoteWire(t *testing.T) {
	manager := &opcdaTestManager{failed: map[string]int32{"QA.NoSuchItem": -1073479673}}
	runtime := NewFieldbusRuntime(&opcdaHandler{manager: manager})
	server := httptest.NewServer(http.StripPrefix("/opcda", runtime))
	t.Cleanup(server.Close)
	client := &RemoteFieldbus{protocol: sourcestream.OPCDA, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		},
	}}}
	t.Cleanup(client.http.CloseIdleConnections)
	definition := sourcestream.SourceDefinition{
		Name: "test", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local", CredentialRef: "credential",
		OPCDA: &sourcestream.OPCDAOptions{
			CLSID:   "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001",
			ItemIDs: []string{"Random.Int4", "QA.NoSuchItem"},
		},
	}
	err := client.Probe(context.Background(), 1, definition.Connection(), sourcestream.Credential{Kind: "basic", Username: "test", Secret: "secret"})
	if err == nil {
		t.Fatal("remote probe succeeded")
	}
	result := sourcehealth.New(sourcehealth.Data, "validation", time.Now(), err)
	if result.Health != "unhealthy" || result.ErrorCode != "SOURCE_POINT_READ_FAILED" || result.Stage != "pointRead" ||
		!strings.Contains(result.Message, "QA.NoSuchItem") || !strings.Contains(result.Message, "HRESULT 0xC0040007") {
		t.Fatalf("unexpected health result: %+v (err=%v)", result, err)
	}
}

func TestOPCDADiscoverAddsDataTypeMetadataForConfiguredPoints(t *testing.T) {
	manager := &opcdaTestManager{values: map[string]any{
		"Bucket Brigade.Boolean": true,
		"Bucket Brigade.String":  "hello-opcda",
		"Bucket Brigade.Int4":    int32(7),
		"Bucket Brigade.UInt32":  uint32(3000000000),
		"Bucket Brigade.Real8":   float64(12.345),
		"Bucket Brigade.Missing": nil,
	}}
	manager.failed = map[string]int32{"Bucket Brigade.Missing": -1073479673}
	runtime := NewFieldbusRuntime(&opcdaHandler{manager: manager})
	defer runtime.Close()
	definition := sourcestream.SourceDefinition{
		Name: "test", Protocol: sourcestream.OPCDA, Endpoint: "opcda://127.0.0.1", RuntimeLocation: "local", CredentialRef: "credential",
		OPCDA: &sourcestream.OPCDAOptions{
			CLSID: "D9A0B0C1-5E21-49C7-9C0E-2D7B6A1F0001",
			ItemIDs: []string{
				"Bucket Brigade.Boolean", "Bucket Brigade.String", "Bucket Brigade.Int4",
				"Bucket Brigade.UInt32", "Bucket Brigade.Real8", "Bucket Brigade.Missing",
			},
			WritableItemIDs: []string{"Bucket Brigade.Boolean", "Bucket Brigade.String", "Bucket Brigade.Int4", "Bucket Brigade.UInt32"},
		},
	}
	body := wireRequest{
		SourceID: 1, Definition: definition, Credential: sourcestream.Credential{Kind: "basic", Username: "test", Secret: "secret"},
	}
	raw, _ := json.Marshal(body)
	recorder := httptest.NewRecorder()
	runtime.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/discover", bytes.NewReader(raw)))
	var response struct {
		Data  []sourcestream.NativeResource `json:"data"`
		Error string                        `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.Error != "" || len(response.Data) != 6 {
		t.Fatalf("unexpected discover response: %s", recorder.Body.String())
	}
	wantTypes := map[string]string{
		"Bucket Brigade.Boolean": "Boolean", "Bucket Brigade.String": "String",
		"Bucket Brigade.Int4": "Integer", "Bucket Brigade.UInt32": "UInt32",
		"Bucket Brigade.Real8": "Double", "Bucket Brigade.Missing": "",
	}
	for _, resource := range response.Data {
		itemID := strings.TrimPrefix(resource.ID, "opcda:")
		if resource.Metadata["dataType"] != wantOrNil(wantTypes[itemID]) {
			t.Fatalf("%s missing dataType metadata: %s", resource.ID, recorder.Body.String())
		}
	}
}

func TestOPCDAWriteCoercesUnsignedValueTypes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		hint  string
		want  any
	}{
		{"ui1", float64(255), "ui1", uint8(255)},
		{"uint16", float64(65535), "UInt16", uint16(65535)},
		{"uint32", float64(3000000000), "uint32", uint32(3000000000)},
		{"dword", float64(4294967295), "dword", uint32(4294967295)},
		{"uint64", float64(1 << 40), "ui8", uint64(1 << 40)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := coerceOPCDAWriteValue(tc.value, tc.hint)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("coerce(%s) = %#v, err=%v; want %#v", tc.hint, got, err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		value any
		hint  string
	}{
		{float64(-1), "ui4"},
		{float64(4294967296), "uint32"},
		{float64(1.5), "uint16"},
	} {
		if _, err := coerceOPCDAWriteValue(tc.value, tc.hint); err == nil {
			t.Fatalf("coerce(%v, %q) accepted invalid unsigned value", tc.value, tc.hint)
		}
	}
}

func wantOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}
