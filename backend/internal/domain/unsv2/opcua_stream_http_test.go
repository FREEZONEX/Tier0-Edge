package unsv2_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/bootstrap"
	"backend/internal/contextx"
	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	handlers "backend/internal/handler/core/unsv2"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/svc"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestStreamObservationHTTPReturnsAuthorizedOPCUABatches(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	src, err := r.CreateSource(ctx, repo.Source{Name: "UA", Protocol: "opcua", Document: `{"protocol":"opcua","role":"client","endpoint":"opc.tcp://private:4840","opcua":{"securityMode":"None","securityPolicy":"None"}}`})
	require.NoError(t, err)
	require.NoError(t, r.ObserveSource(ctx, src.ID, src.Revision, "healthy", "", nil))
	alias := strconv.FormatInt(src.ID, 10)
	points := []string{"opcua:ns=2;s=Level"}
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{{ID: alias, Resources: points}}, Topics: []streamexec.ProgramTopic{},
		Entries: []streamexec.ProgramEntry{{ID: "sample", Kind: "source-event", SourceID: alias, ResourceRefs: points}},
	}
	doc := fmt.Sprintf(`{"script":"module.exports=api=>{const s=api.sources.use({id:'%s',resources:['opcua:ns=2;s=Level']});api.stream.onMessage({id:'sample',source:s,resourceRefs:['opcua:ns=2;s=Level']},()=>{});};"}`, alias)
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "UA acquisition", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	stream, v, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{{Alias: alias, SourceID: src.ID, ConfigRevision: src.ConfigRevision, Resources: points}})
	require.NoError(t, err)
	_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, v.ID)
	require.NoError(t, err)
	ts := time.Now().UnixMilli()
	b := &sourcehealth.OPCUAReadBatch{Method: "poll", Total: 1, BatchNumber: 1, Requested: 1, Unknown: 1, StatusCode: "BadTimeout", ObservedAt: ts}
	obs := sourcehealth.OPCUAObservation{Method: "poll", Scope: "stream", Stage: "read", ObservedAt: ts, Code: "BadTimeout", ReadBatch: b}
	require.NoError(t, r.RecordStreamOPCUAAcquisition(ctx, stream.ID, v.ID, "sample", src.ID, src.ConfigRevision, sourcehealth.OPCUAAcquisition{Latest: &obs, LastFailure: &obs, Batches: []sourcehealth.OPCUAObservation{obs}}))

	rt := sourcestream.New(nil, nil, "")
	t.Cleanup(rt.Close)
	service := unsv2.New(unsmeta.New(), nil)
	service.SetSourceRuntime(rt)
	handler := handlers.UnsV2StreamObservationGetHandler(&svc.ServiceContext{App: &bootstrap.App{UnsV2: service, SourceStream: rt}})
	post := func(caller contextx.Subject, status int, body ...string) *httptest.ResponseRecorder {
		t.Helper()
		payload := fmt.Sprintf(`{"id":"%d"}`, stream.ID)
		if len(body) > 0 {
			payload = body[0]
		}
		req := httptest.NewRequestWithContext(contextx.WithSubject(ctx, caller), http.MethodPost, "/api/core/v2/uns/streams/observation/get", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		return w
	}
	viewer := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream": {}}}
	got := post(viewer, http.StatusOK)
	full := post(viewer, http.StatusOK, fmt.Sprintf(`{"id":"%d","view":"full"}`, stream.ID))
	require.Contains(t, full.Body.String(), `"opcuaAcquisition"`)
	require.Contains(t, full.Body.String(), `"state":"noEvidence"`)
	var response struct {
		Data struct {
			OPCUAAcquisition []struct {
				SourceID    string `json:"sourceId"`
				VersionID   string `json:"versionId"`
				LastFailure struct{ Code string }
				Batches     []struct{ ReadBatch *sourcehealth.OPCUAReadBatch }
			} `json:"opcuaAcquisition"`
		}
	}
	require.NoError(t, json.Unmarshal(got.Body.Bytes(), &response))
	require.Len(t, response.Data.OPCUAAcquisition, 1)
	report := response.Data.OPCUAAcquisition[0]
	require.Equal(t, strconv.FormatInt(v.ID, 10), report.VersionID)
	require.Equal(t, alias, report.SourceID)
	require.Equal(t, "BadTimeout", report.LastFailure.Code)
	require.Len(t, report.Batches, 1)
	require.Equal(t, 1, report.Batches[0].ReadBatch.Unknown)
	require.NotContains(t, got.Body.String(), "opc.tcp://private")
	viewer.ResourceKeys = map[string]struct{}{"uns.source": {}}
	require.NotContains(t, post(viewer, http.StatusForbidden).Body.String(), "BadTimeout")
	viewer.ResourceKeys = map[string]struct{}{"uns.stream": {}}
	viewer.AuthType, viewer.APIKeyUsageType, viewer.KeyType, viewer.APIKeyAppID = "apiKey", repo.APIKeyUsageAppData, "app", "fixture"
	require.NotContains(t, post(viewer, http.StatusForbidden).Body.String(), "BadTimeout")
}
