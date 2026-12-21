package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

type rangePreviewRuntime struct {
	adsPreviewRuntime
	calls int
}

func (r *rangePreviewRuntime) PollOnce(_ context.Context, _ int64, _ RuntimeSource, _ Credential, emit func(SourceInput) error) error {
	r.calls++
	return emit(SourceInput{ResourceRef: "modbus:a", Data: map[string]any{"values": []uint16{21, 15}}, ReceivedAt: 1200})
}

func TestTagPreviewModbusRange(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.read", "uns.source", "uns.source.manage", "uns.stream.execute")
	source := SourceDefinition{Name: "preview", Protocol: ModbusTCP, RuntimeLocation: "local", Endpoint: "tcp://127.0.0.1:502", Modbus: &ModbusOptions{UnitID: 1}}
	doc, err := json.Marshal(source)
	require.NoError(t, err)
	row, err := repo.NewSourceStreamRepo(store).CreateSource(ctx, repo.Source{ID: 9181, Name: source.Name, Protocol: "modbus-tcp", Document: string(doc)})
	require.NoError(t, err)
	rt := &rangePreviewRuntime{}
	svc := New(rt, nil, "")
	t.Cleanup(svc.Close)
	def := programV2Definition("")
	def.ProgramSources = []ProgramSourceBinding{{Alias: "tags", SourceID: "9181", Resources: []string{"modbus:a"}, ConfigRevision: row.ConfigRevision, Acquisition: map[string]json.RawMessage{"ranges": json.RawMessage(`[{"id":"a","table":"holding-register","address":0,"quantity":2}]`)}}}
	def.Extensions = map[string]json.RawMessage{"pointOutput": json.RawMessage(`{"policy":{"mode":"every"},"tags":[{"tagCode":"a","name":"test","resourceRef":"modbus:a","address":"0","elementIndex":0,"dataType":"integer","scale":2,"offset":1},{"tagCode":"b","name":"other","resourceRef":"modbus:a","address":"1","dataType":"integer","elementIndex":1}]}`)}
	require.NoError(t, def.indexPointOutput())
	entry := streamexec.ProgramEntry{ID: "preview", Kind: "source-event", SourceID: "9181", ResourceRefs: []string{"modbus:a"}}
	m := streamexec.ProgramManifest{Entries: []streamexec.ProgramEntry{entry}, Sources: []streamexec.ProgramSource{{ID: "9181", Resources: entry.ResourceRefs}}}
	poll := json.RawMessage(`"poll"`)

	_, err = svc.previewTags(ctx, def, m, entry, poll, true)
	require.ErrorIs(t, err, ErrForbidden)
	_, err = svc.previewTags(ctx, def, m, entry, json.RawMessage(`"subscribe"`), false)
	require.ErrorIs(t, err, ErrForbidden)
	view, err := svc.previewTags(ctx, def, m, entry, poll, false)
	require.NoError(t, err)
	require.Equal(t, 1, rt.calls)
	result, err := json.Marshal(view["result"])
	require.NoError(t, err)
	var data struct {
		Data map[string]struct {
			Raw  int
			Data struct{ Value int }
		}
	}
	require.NoError(t, json.Unmarshal(result, &data))
	require.Equal(t, 21, data.Data["a"].Raw)
	require.Equal(t, 43, data.Data["a"].Data.Value)
	require.Equal(t, 15, data.Data["b"].Raw)
	require.Equal(t, 15, data.Data["b"].Data.Value)
}

func TestTagPreviewError(t *testing.T) {
	for cause, want := range map[error]string{
		ErrSourcePointRejected:         "SourceStream.pointRejected",
		ErrSourceTransportDisconnected: "SourceStream.runError.SOURCE_DEVICE_CONNECT_FAILED",
		context.DeadlineExceeded:       "SourceStream.runError.SOURCE_READ_TIMEOUT",
		errors.New("unknown"):          "SourceStream.runError.SOURCE_READ_FAILED",
	} {
		require.EqualError(t, tagPreviewError(errors.Join(errors.New("private device detail"), cause)), want)
	}
}
