package unsv2

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	testrequire "github.com/stretchr/testify/require"
)

func TestEngineerOperationRequiresOwnActionAndResource(t *testing.T) {
	grant := FleetEngineerScope{Action: "execute", StreamIDs: []string{"71"}}
	invoke := json.RawMessage(`{"id":"71","entryId":"writeback","expectedActiveVersion":"7"}`)
	testrequire.NoError(t, grant.authorize("streamProgramInvoke", invoke))
	for _, tc := range []struct{ name, operation, data string }{
		{"sibling", "streamProgramInvoke", `{"id":"72","entryId":"writeback","expectedActiveVersion":"7"}`},
		{"inferred entry", "streamProgramInvoke", `{"id":"71","expectedActiveVersion":"7"}`},
		{"inferred release", "streamProgramInvoke", `{"id":"71","entryId":"writeback"}`},
		{"batch", "streamProgramInvoke", `{"id":"71","entryId":"writeback","expectedActiveVersion":"7","items":[]}`},
		{"editor", "streamDocumentUpdate", `{"id":"71"}`},
		{"publisher", "streamProgramDeploy", `{"id":"71"}`},
		{"raw device request", "sourceResourceRead", `{"id":"71"}`},
		{"generic transaction", "recordTransactionExecute", `{"items":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testrequire.Error(t, grant.authorize(tc.operation, json.RawMessage(tc.data)))
		})
	}
	edit := FleetEngineerScope{Action: "edit", StreamIDs: []string{"71"}}
	testrequire.NoError(t, edit.authorize("streamDocumentUpdate", json.RawMessage(`{"id":"71"}`)))
	testrequire.Error(t, edit.authorize("sourceDocumentCreate", json.RawMessage(`{}`)))
	testrequire.Error(t, edit.authorize("streamDocumentCreate", json.RawMessage(`{}`)))
	testrequire.Error(t, edit.authorize("streamProgramInvoke", invoke))
	edit.All = true
	testrequire.NoError(t, edit.authorize("sourceDocumentCreate", json.RawMessage(`{}`)))
	testrequire.Error(t, edit.authorize("sourceDocumentCreate", json.RawMessage(`{"credentials":{}}`)))
	testrequire.Error(t, edit.authorize("sourceProbe", json.RawMessage(`{"mode":"data"}`)))
	testrequire.Error(t, edit.authorize("sourceNativeCredentialsUpdate", json.RawMessage(`{}`)))
}

func TestFleetSingleStreamChecksOnlySignedTarget(t *testing.T) {
	ctx := repo.WithHiddenStreams(context.Background(), []int64{71})
	for _, op := range []string{"streamDocumentGet", "streamProgramInvoke"} {
		packet := FleetRuntimePacket{Operation: op, Data: json.RawMessage(`{"id":"71"}`)}
		testrequire.Error(t, packet.BindStreamVisibility(ctx, "edge"))
		packet.Data = json.RawMessage(`{"id":"72"}`)
		testrequire.NoError(t, packet.BindStreamVisibility(ctx, "edge"))
		testrequire.Empty(t, packet.HiddenStreamIDs)
	}
	for _, op := range []string{"streamProgramList", "sourceDocumentGet"} {
		packet := FleetRuntimePacket{Operation: op}
		testrequire.NoError(t, packet.BindStreamVisibility(ctx, "edge"))
		testrequire.Equal(t, []int64{71}, packet.HiddenStreamIDs)
	}
}

func TestEngineerScopedStreamPagesAndRuns(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	source, err := r.CreateSource(ctx, repo.Source{Name: "Acquisition", Protocol: "mqtt", Document: `{}`})
	testrequire.NoError(t, err)
	svc := &Service{sourceRuntime: &sourcestream.Service{}}
	var ids, runs []string
	for _, name := range []string{"Older assigned", "Newer sibling"} {
		stream, err := r.CreateStream(ctx, repo.Stream{SourceID: source.ID, Name: name, Model: "publish", Document: `{"version":1}`}, nil)
		testrequire.NoError(t, err)
		runID := uuid.NewString()
		err = r.CreateRun(ctx, repo.StreamRun{ID: runID, StreamID: stream.ID, SourceID: source.ID, Model: "publish", Status: "succeeded", Summary: `{}`, CreatedAt: time.Now().UnixMilli()})
		testrequire.NoError(t, err)
		ids, runs = append(ids, fmt.Sprint(stream.ID)), append(runs, runID)
	}
	request := func(op, data string) (any, error) {
		packet := FleetRuntimePacket{Operation: op, Actor: "23/0/", Data: json.RawMessage(data), Permissions: []string{"uns.stream", "uns.stream.manage"},
			EngineerScope: &FleetEngineerScope{Action: "read", StreamIDs: ids[:1]}}
		return svc.ExecuteFleetRuntime(ctx, "center", FleetRuntimeTarget(packet), packet)
	}
	page, err := request("streamProgramList", `{"page":1,"size":1}`)
	testrequire.NoError(t, err)
	encoded, err := json.Marshal(page)
	testrequire.NoError(t, err)
	testrequire.Contains(t, string(encoded), "Older assigned")
	testrequire.NotContains(t, string(encoded), "Newer sibling")
	testrequire.Contains(t, string(encoded), `"total":1`)
	_, err = request("streamRunGet", fmt.Sprintf(`{"runId":%q}`, runs[0]))
	testrequire.NoError(t, err)
	_, err = request("streamRunGet", fmt.Sprintf(`{"runId":%q}`, runs[1]))
	testrequire.Error(t, err)
	_, err = request("streamRunsList", `{}`)
	testrequire.Error(t, err)
}
