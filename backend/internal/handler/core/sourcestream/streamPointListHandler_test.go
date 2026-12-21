package sourcestream_test

// 验证订阅清单的会话和 Stream 读取权限、分页边界、版本切换及尚无订阅时的返回。
import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/sourcestream"
	handler "backend/internal/handler/core/sourcestream"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/svc"
	"backend/internal/svc/svctest"

	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest/pathvar"
)

func pointStreamFixture(t *testing.T) (*svc.ServiceContext, int64, int64) {
	t.Helper()
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	service := svctest.NewTestServiceContext(t)
	service.App.SourceStream = sourcestream.New(nil, nil, "")
	ctx := t.Context()
	r := repo.NewSourceStreamRepo(service.App.Store)
	manifest := streamexec.ProgramManifest{
		Entries: []streamexec.ProgramEntry{{ID: "collect", Kind: "request"}},
		Sources: []streamexec.ProgramSource{}, Topics: []streamexec.ProgramTopic{},
	}
	const doc = `{"script":"run"}`
	stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: "points", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{})
	require.NoError(t, err)
	_, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	return service, stream.ID, version.ID
}

func TestStreamPointListRequiresStreamRead(t *testing.T) {
	service, streamID, versionID := pointStreamFixture(t)
	gate := service.Permission(handler.StreamPointListHandler(service))
	ctx := t.Context()
	id := strconv.FormatInt(streamID, 10)
	read := func(resource, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/core/uns/streams/"+id+"/points/list", strings.NewReader(body))
		req = pathvar.WithVars(req, map[string]string{"streamId": id})
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(service.App.Audit.WithState(req.Context()))
		response := httptest.NewRecorder()
		if resource == "" {
			service.SessionAuth(gate)(response, req)
		} else {
			subject := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{resource: {}}}
			gate(response, req.WithContext(contextx.WithSubject(req.Context(), subject)))
		}
		require.Equal(t, status, response.Code, response.Body.String())
		if status == http.StatusOK {
			require.True(t, audit.StateFromContext(req.Context()).Suppressed)
		}
		return response
	}
	body := fmt.Sprintf(`{"activeVersion":"%d","entryId":"collect","page":1,"size":200,"search":"T"}`, versionID)
	read("", body, http.StatusUnauthorized)
	read("uns.source", body, http.StatusForbidden)
	read("uns.stream", `{"activeVersion":"1","page":1,"size":1}`, http.StatusBadRequest)
	read("uns.stream", `{"activeVersion":1,"entryId":"collect","page":1,"size":1}`, http.StatusBadRequest)
	read("uns.stream", strings.Replace(body, `"size":200`, `"size":201`, 1), http.StatusBadRequest)
	read("uns.stream", fmt.Sprintf(`{"activeVersion":"%d","entryId":"collect","page":1,"size":1}`, versionID+1), http.StatusConflict)
	resp := read("uns.stream", body, http.StatusOK)
	require.JSONEq(t, fmt.Sprintf(`{"code":200,"msg":"success","data":{"activeVersion":"%d","available":false,"total":0,"list":[]}}`, versionID), resp.Body.String())
	ctx = repo.WithHiddenStreams(ctx, []int64{streamID})
	read("uns.stream", body, http.StatusForbidden)
}
