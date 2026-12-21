package datacatalog

// 测试目标：血缘导出管理接口把领域结果和错误映射成页面可用的响应与 i18n 消息键。
// 正常路径：读取默认设置、保存设置、立即同步。
// 异常路径：设置无效、目录地址格式错误或指向禁用地址、缺少或格式错误的令牌、并发修改、未开启时同步。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"backend/internal/domain/lineage"
	respx "backend/internal/httpx"
	"backend/internal/openlineage"
	"backend/internal/svc/svctest"
	"backend/internal/types"

	"github.com/stretchr/testify/require"
)

type stubPlanner struct{}

func (stubPlanner) Plan(context.Context, lineage.Settings) ([]openlineage.JobSpec, error) {
	return []openlineage.JobSpec{{Name: "streams/1", JobType: "STREAM_PROGRAM", ProcessingType: openlineage.ProcessingStreaming}}, nil
}

type stubDestination struct{}

func (stubDestination) Post(context.Context, lineage.Target, []byte) (int, string, error) {
	return 200, "", nil
}

func requireHTTPError(t *testing.T, err error, status int, msg string) {
	t.Helper()
	var httpErr *respx.HTTPError
	require.True(t, errors.As(err, &httpErr), "%v", err)
	require.Equal(t, status, httpErr.Status)
	require.Equal(t, msg, httpErr.Msg)
}

func TestOpenLineageLogic(t *testing.T) {
	svcCtx := svctest.NewTestServiceContext(t)
	svcCtx.App.Lineage = lineage.New(stubDestination{}, stubPlanner{}, "Tier0 Enterprise", "test", lineage.WithTokenSecret([]byte("test-secret")))
	ctx := svctest.CtxWithUser(1)

	resp, err := NewOpenLineageGetLogic(ctx, svcCtx).OpenLineageGet()
	require.NoError(t, err)
	view := resp.Data.(lineage.View)
	require.False(t, view.Settings.Enabled)
	require.Equal(t, "/events/openlineage/generic-openlineage/api/v1/lineage", view.DefaultPaths["atlan"])

	_, err = NewOpenLineageSyncLogic(ctx, svcCtx).OpenLineageSync(&types.OpenLineageSyncReq{})
	requireHTTPError(t, err, 400, "OpenLineage.error.disabled")

	const endpoint = "https://tenant.atlan.example"
	update := func(req types.OpenLineageSettingsReq) (*types.Envelope, error) {
		return NewOpenLineageUpdateLogic(ctx, svcCtx).OpenLineageUpdate(&req)
	}
	_, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: endpoint, Token: "t", Profile: "kafka", JobNamespace: "ns"})
	requireHTTPError(t, err, 400, "OpenLineage.error.invalid")
	_, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: "tenant.atlan.example", Token: "t", JobNamespace: "ns"})
	requireHTTPError(t, err, 400, "OpenLineage.error.endpoint")
	_, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: "http://127.0.0.1:5000", Token: "t", JobNamespace: "ns"})
	requireHTTPError(t, err, 400, "OpenLineage.error.endpointNotAllowed")
	_, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: endpoint, AuthType: "bearer", JobNamespace: "ns"})
	requireHTTPError(t, err, 400, "OpenLineage.error.tokenRequired")
	_, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: endpoint, Token: "a b", JobNamespace: "ns"})
	requireHTTPError(t, err, 400, "OpenLineage.error.token")

	resp, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: endpoint, AuthType: "bearer", Token: "atlan-api-token",
		JobNamespace: "tier0-prod", IncludeApps: true})
	require.NoError(t, err)
	view = resp.Data.(lineage.View)
	require.Equal(t, int64(1), view.Settings.Revision)
	require.Equal(t, int64(1), view.Settings.UpdatedBy)
	require.True(t, view.Settings.HasToken)
	encoded, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "atlan-api-token")

	_, err = update(types.OpenLineageSettingsReq{Enabled: true, Endpoint: endpoint, JobNamespace: "x", Revision: 0})
	requireHTTPError(t, err, 409, "OpenLineage.error.revision")

	resp, err = NewOpenLineageSyncLogic(ctx, svcCtx).OpenLineageSync(&types.OpenLineageSyncReq{})
	require.NoError(t, err)
	view = resp.Data.(lineage.View)
	require.Equal(t, 1, view.Status.Jobs)
	require.Equal(t, 1, view.Status.Pending)
}
