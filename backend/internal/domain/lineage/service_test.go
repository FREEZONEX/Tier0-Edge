package lineage

// 测试目标：血缘导出的设置、令牌、对账、投递和状态在真实 PostgreSQL 上的行为。
// 正常路径：首次对账入队、无变化不重复入队、变化/下线/全部重发/目标变更、投递顺序与令牌、状态统计、
// 同一地址沿用已保存令牌。
// 异常路径：设置校验与并发版本冲突、地址格式与禁用地址、缺少令牌、换地址需重填令牌、令牌加密存储且不回显、
// 部署密钥变化后令牌不可读、旧版按 Source 保存的设置不再投递、非 2xx 响应重试、放弃的投递冷却后重试、
// 关闭导出或目标变更后旧事件不再发送、规划失败记录错误。

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"backend/internal/openlineage"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

type fakePlanner struct {
	jobs []openlineage.JobSpec
	err  error
}

func (p *fakePlanner) Plan(context.Context, Settings) ([]openlineage.JobSpec, error) {
	return append([]openlineage.JobSpec{}, p.jobs...), p.err
}

func (p *fakePlanner) DefaultNamespace(context.Context) string { return "tier0://test-node" }

type post struct {
	Target Target
	Event  openlineage.RunEvent
}

type fakeDestination struct {
	posts  []post
	status int
}

func (d *fakeDestination) Post(_ context.Context, target Target, body []byte) (int, string, error) {
	var event openlineage.RunEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return 0, "", err
	}
	d.posts = append(d.posts, post{Target: target, Event: event})
	if d.status == 0 {
		return 200, "", nil
	}
	return d.status, `{"error":"rejected"}`, nil
}

func job(name string, inputs ...string) openlineage.JobSpec {
	spec := openlineage.JobSpec{Name: name, JobType: "STREAM_PROGRAM", ProcessingType: openlineage.ProcessingStreaming,
		Outputs: []openlineage.DatasetSpec{{Namespace: "tier0://test-node", Name: "collections/" + name}}}
	for _, input := range inputs {
		spec.Inputs = append(spec.Inputs, openlineage.DatasetSpec{Namespace: "mqtt://broker:1883", Name: input})
	}
	return spec
}

type harness struct {
	t           *testing.T
	ctx         context.Context
	service     *Service
	planner     *fakePlanner
	destination *fakeDestination
	clock       time.Time
}

func newHarness(t *testing.T) *harness {
	store, _ := testkit.NewTestDB(t)
	_ = store
	h := &harness{t: t, ctx: context.Background(), planner: &fakePlanner{}, destination: &fakeDestination{},
		clock: time.UnixMilli(1795600000000)}
	h.service = h.newService(testSecret)
	return h
}

const (
	testSecret   = "test-deployment-secret"
	testEndpoint = "https://tenant.atlan.example"
	testToken    = "atlan-api-token"
)

func (h *harness) newService(secret string) *Service {
	return New(h.destination, h.planner, "Tier0 Enterprise", "3.0.0", WithClock(func() time.Time { return h.clock }),
		WithTokenSecret([]byte(secret)))
}

func (h *harness) revision() int64 {
	h.t.Helper()
	current, err := loadSettings(h.ctx, h.ctx)
	require.NoError(h.t, err)
	return current.Revision
}

func (h *harness) rawSetting() string {
	h.t.Helper()
	raw, err := repo.NewSystemSettingRepo(h.ctx).GetSetting(h.ctx, settingsKey)
	require.NoError(h.t, err)
	return raw
}

func (h *harness) enable(changes ...func(*Settings)) View {
	h.t.Helper()
	settings := Settings{Enabled: true, Endpoint: testEndpoint, AuthType: AuthBearer, Profile: openlineage.ProfileAtlan,
		JobNamespace: "tier0-prod", IncludeApps: true, Revision: h.revision()}
	for _, change := range changes {
		change(&settings)
	}
	view, err := h.service.Update(h.ctx, UpdateInput{Settings: settings, Token: testToken, UserID: 1})
	require.NoError(h.t, err)
	return view
}

func (h *harness) outbox() []repo.OutboxEvent {
	h.t.Helper()
	var rows []repo.OutboxEvent
	require.NoError(h.t, repo.GetCommonConn(h.ctx).Where("event_type = ?", DeliveryEventType).Order("id").Find(&rows).Error)
	return rows
}

func payloadOf(t *testing.T, event repo.OutboxEvent) deliveryPayload {
	var payload deliveryPayload
	require.NoError(t, json.Unmarshal(event.Payload, &payload))
	return payload
}

func TestUpdate_ValidatesAndVersionsSettings(t *testing.T) {
	h := newHarness(t)
	reject := func(settings Settings, token, field, reason string) {
		t.Helper()
		_, err := h.service.Update(h.ctx, UpdateInput{Settings: settings, Token: token})
		var fieldErr *FieldError
		require.ErrorAs(t, err, &fieldErr)
		require.Equal(t, field, fieldErr.Field)
		require.Equal(t, reason, fieldErr.Reason)
		require.ErrorIs(t, err, ErrInvalidSettings)
	}
	valid := Settings{Enabled: true, Endpoint: testEndpoint, JobNamespace: "ns"}
	with := func(change func(*Settings)) Settings {
		next := valid
		change(&next)
		return next
	}
	reject(with(func(s *Settings) { s.Endpoint = "" }), testToken, "endpoint", "required")
	reject(with(func(s *Settings) { s.JobNamespace = "" }), testToken, "jobNamespace", "required")
	reject(with(func(s *Settings) { s.IntervalSeconds = 5 }), testToken, "intervalSeconds", "outOfRange")
	reject(with(func(s *Settings) { s.DatasetNamespace = "tier0://u:p@host" }), testToken, "datasetNamespace", "invalid")
	reject(with(func(s *Settings) { s.AuthType = "basic" }), testToken, "authType", "unsupported")
	for _, endpoint := range []string{"ftp://catalog.example", "https://user:pass@catalog.example", "https://catalog.example?key=1",
		"https://catalog.example#x", "catalog.example", "https://", "https://catalog example"} {
		reject(with(func(s *Settings) { s.Endpoint = endpoint }), testToken, "endpoint", "invalid")
	}
	for _, endpoint := range []string{"http://localhost:5000", "http://api.localhost", "http://127.0.0.1:5000", "http://[::1]:5000",
		"http://169.254.169.254", "http://0.0.0.0"} {
		reject(with(func(s *Settings) { s.Endpoint = endpoint }), testToken, "endpoint", "notAllowed")
	}
	reject(valid, "", "token", "required")
	reject(valid, "line\nbreak", "token", "invalid")
	reject(valid, "two words", "token", "invalid")

	view := h.enable()
	require.Equal(t, int64(1), view.Settings.Revision)
	require.Equal(t, DefaultPaths[openlineage.ProfileAtlan], view.Settings.Path, "the target default path is filled in")
	require.Equal(t, int64(DefaultIntervalSeconds), view.Settings.IntervalSeconds)
	require.Equal(t, "tier0://test-node", view.DefaultDatasetNamespace)
	require.True(t, view.Settings.HasToken)
	require.False(t, view.TokenUnreadable)
	encoded, err := json.Marshal(view)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), testToken, "the token is never returned")
	require.NotContains(t, string(encoded), "tokenSealed")
	require.NotContains(t, h.rawSetting(), testToken, "the token is stored encrypted")
	require.Contains(t, h.rawSetting(), `"tokenSealed"`)

	_, err = h.service.Update(h.ctx, UpdateInput{Settings: with(func(s *Settings) { s.Revision = 0 }), Token: testToken})
	require.ErrorIs(t, err, ErrRevision, "a stale page cannot overwrite newer settings")
}

func TestUpdate_KeepsTokenOnlyForTheSameAddress(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a")}
	h.enable()
	update := func(token string, change func(*Settings)) (View, error) {
		settings, err := loadSettings(h.ctx, h.ctx)
		require.NoError(t, err)
		change(&settings)
		return h.service.Update(h.ctx, UpdateInput{Settings: settings, Token: token})
	}
	deliverOnce := func() Target {
		t.Helper()
		h.destination.posts = nil
		_, err := h.service.Reconcile(h.ctx, true)
		require.NoError(t, err)
		rows := h.outbox()
		require.NoError(t, h.service.Deliver(h.ctx, rows[len(rows)-1]))
		require.NotEmpty(t, h.destination.posts)
		return h.destination.posts[0].Target
	}

	view, err := update("", func(s *Settings) { s.Path = "/custom/lineage"; s.Endpoint = "https://TENANT.atlan.example/" })
	require.NoError(t, err, "the same scheme, host and port keeps the saved token")
	require.True(t, view.Settings.HasToken)
	require.Equal(t, "https://TENANT.atlan.example", view.Settings.Endpoint)
	require.Equal(t, Target{URL: "https://TENANT.atlan.example/custom/lineage", Token: testToken}, deliverOnce())

	view, err = update("Bearer rotated-token", func(*Settings) {})
	require.NoError(t, err)
	require.True(t, view.Settings.HasToken)
	require.Equal(t, "rotated-token", deliverOnce().Token, "a pasted Bearer prefix is removed")

	_, err = update("", func(s *Settings) { s.Endpoint = "https://other.example" })
	var field *FieldError
	require.ErrorAs(t, err, &field, "a new address needs the token again")
	require.Equal(t, "token", field.Field)
	_, err = update("", func(s *Settings) { s.Endpoint = "http://tenant.atlan.example" })
	require.ErrorAs(t, err, &field, "a new scheme needs the token again")

	view, err = update("", func(s *Settings) { s.Enabled = false; s.Endpoint = "https://other.example" })
	require.NoError(t, err)
	require.False(t, view.Settings.HasToken, "the old token is not kept for another address")
	require.NotContains(t, h.rawSetting(), `"tokenSealed"`)

	view, err = update("", func(s *Settings) { s.Enabled = true; s.Endpoint = "https://marquez.example"; s.AuthType = AuthNone })
	require.NoError(t, err)
	require.False(t, view.Settings.HasToken)
	require.Equal(t, Target{URL: "https://marquez.example/custom/lineage"}, deliverOnce(), "no Authorization without a token")

	view, err = update("ignored-token", func(*Settings) {})
	require.NoError(t, err)
	require.False(t, view.Settings.HasToken, "a token is only kept for bearer authentication")
}

func TestToken_UnreadableAfterDeploymentSecretChanges(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a")}
	h.enable()
	_, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)

	other := h.newService("another-secret")
	view, err := other.View(h.ctx)
	require.NoError(t, err)
	require.True(t, view.TokenUnreadable)
	require.ErrorIs(t, other.Deliver(h.ctx, h.outbox()[0]), ErrTokenUnreadable, "delivery waits for a new token")
	require.Empty(t, h.destination.posts)

	unconfigured := h.newService("")
	_, err = unconfigured.Update(h.ctx, UpdateInput{Settings: Settings{Enabled: true, Endpoint: testEndpoint, JobNamespace: "ns",
		Revision: h.revision()}, Token: testToken})
	require.ErrorContains(t, err, "not configured")
}

func TestLoad_SourceBasedSettingsAreNotDelivered(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, repo.NewSystemSettingRepo(h.ctx).PutSetting(h.ctx, settingsKey,
		`{"enabled":true,"sourceId":42,"profile":"atlan","jobNamespace":"tier0-prod","includeApps":true,"revision":3}`))
	settings, err := loadSettings(h.ctx, h.ctx)
	require.NoError(t, err)
	require.False(t, settings.Enabled, "settings without a catalog address stay off")
	require.Equal(t, int64(3), settings.Revision)
	due, err := h.service.due(h.ctx)
	require.NoError(t, err)
	require.False(t, due)
	view := h.enable()
	require.True(t, view.Settings.Enabled)
	require.NotContains(t, h.rawSetting(), "sourceId")
}

func TestReconcile_EnqueuesOnlyChangedJobs(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a"), job("streams/2", "b")}
	summary, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, Summary{}, summary, "nothing is planned while export is off")
	require.Empty(t, h.outbox())

	h.enable()
	summary, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 2, summary.Enqueued)
	rows := h.outbox()
	require.Len(t, rows, 2)
	first := payloadOf(t, rows[0])
	require.Equal(t, "streams/1", first.Job)
	require.Len(t, first.Events, 2, "Atlan gets START and COMPLETE")
	require.Equal(t, "tier0-prod", first.Events[1].Job.Namespace)
	require.Equal(t, first.RunID, first.Events[0].Run.RunID)
	require.Equal(t, "streams/1", rows[0].AggregateID)

	summary, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 0, summary.Enqueued+summary.Removed+summary.Retried)
	require.Len(t, h.outbox(), 2, "unchanged jobs are not resent")

	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a", "c")}
	summary, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Enqueued)
	require.Equal(t, 1, summary.Removed)
	rows = h.outbox()
	require.Len(t, rows, 4)
	removal := payloadOf(t, rows[3])
	require.True(t, removal.Removed)
	require.Equal(t, "streams/2", removal.Job)
	require.Empty(t, removal.Events[1].Inputs)
	require.Empty(t, removal.Events[1].Outputs)

	summary, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 0, summary.Enqueued+summary.Removed, "a removal is declared once")

	summary, err = h.service.Reconcile(h.ctx, true)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Enqueued, "a full resend declares every current job again")
	require.Len(t, h.outbox(), 5, "a full resend gets fresh event IDs")

	h.enable(func(s *Settings) { s.Profile = openlineage.ProfileSnowflake })
	summary, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Enqueued, "a new target receives everything")
	rows = h.outbox()
	last := payloadOf(t, rows[len(rows)-1])
	require.Len(t, last.Events, 1, "Snowflake gets COMPLETE only")
	require.Equal(t, openlineage.EventComplete, last.Events[0].EventType)
}

func TestReconcile_RetriesAbandonedDeliveriesAfterCooldown(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a")}
	h.enable()
	_, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	row := h.outbox()[0]
	require.NoError(t, repo.GetCommonConn(h.ctx).Table("sys_outbox_event").Where("id = ?", row.ID).
		Updates(map[string]any{"status": "dead", "attempts": 5, "last_error": "HTTP 503", "updated_time": h.clock.Add(-10 * time.Minute)}).Error)
	summary, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 0, summary.Retried, "abandoned deliveries wait for the cooldown")

	view, err := h.service.View(h.ctx)
	require.NoError(t, err)
	require.Equal(t, 1, view.Status.Failed)
	require.Equal(t, "HTTP 503", view.Status.Failures[0].Error)
	require.True(t, view.Status.Failures[0].Abandoned)

	h.clock = h.clock.Add(2 * time.Hour)
	summary, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Retried)
	rows := h.outbox()
	require.Len(t, rows, 2)
	require.Equal(t, payloadOf(t, rows[0]).RunID, payloadOf(t, rows[1]).RunID, "a retry reuses the run")
	require.NotEqual(t, rows[0].EventID, rows[1].EventID)
}

func TestDeliver_SendsPlannedEventsInOrder(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a")}
	h.enable(func(s *Settings) { s.Path = "/custom/lineage" })
	_, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	event := h.outbox()[0]

	require.NoError(t, h.service.Deliver(h.ctx, event))
	require.Len(t, h.destination.posts, 2)
	require.Equal(t, openlineage.EventStart, h.destination.posts[0].Event.EventType)
	require.Equal(t, openlineage.EventComplete, h.destination.posts[1].Event.EventType)
	require.Equal(t, Target{URL: testEndpoint + "/custom/lineage", Token: testToken}, h.destination.posts[0].Target)

	h.destination.status = 401
	err = h.service.Deliver(h.ctx, event)
	require.ErrorContains(t, err, "HTTP 401", "a rejected event is retried by the outbox")

	h.destination.status, h.destination.posts = 0, nil
	h.enable(func(s *Settings) { s.JobNamespace = "other" })
	require.NoError(t, h.service.Deliver(h.ctx, event))
	require.Empty(t, h.destination.posts, "events planned for another target are dropped")

	h.enable(func(s *Settings) { s.Enabled = false })
	require.NoError(t, h.service.Deliver(h.ctx, event))
	require.Empty(t, h.destination.posts)
	value, err := loadState(h.ctx, h.ctx)
	require.NoError(t, err)
	require.Empty(t, value.Jobs, "turning export off forgets what was declared")
}

func TestView_CountsDeliveryStates(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1"), job("streams/2"), job("streams/3")}
	h.enable()
	_, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	rows := h.outbox()
	db := repo.GetCommonConn(h.ctx).Table("sys_outbox_event")
	require.NoError(t, db.Where("id = ?", rows[0].ID).Update("status", "done").Error)
	require.NoError(t, repo.GetCommonConn(h.ctx).Table("sys_outbox_event").Where("id = ?", rows[1].ID).Updates(map[string]any{"attempts": 2, "last_error": "timeout"}).Error)
	view, err := h.service.View(h.ctx)
	require.NoError(t, err)
	require.Equal(t, 3, view.Status.Jobs)
	require.Equal(t, 1, view.Status.Delivered)
	require.Equal(t, 1, view.Status.Retrying)
	require.Equal(t, 1, view.Status.Pending)
	require.Len(t, view.Status.Failures, 1)
	require.False(t, view.Status.Failures[0].Abandoned)
	require.Equal(t, 3, view.Status.LastSummary.Enqueued)
}

func TestReconcile_RecordsPlanningFailure(t *testing.T) {
	h := newHarness(t)
	h.enable()
	h.planner.err = errors.New("uns database unavailable")
	_, err := h.service.Reconcile(h.ctx, false)
	require.ErrorContains(t, err, "uns database unavailable")
	view, err := h.service.View(h.ctx)
	require.NoError(t, err)
	require.Equal(t, "uns database unavailable", view.Status.LastError)
	require.Empty(t, h.outbox())

	_, err = h.service.Sync(h.ctx, false)
	require.Error(t, err)
	h.planner.err = nil
	view, err = h.service.Sync(h.ctx, false)
	require.NoError(t, err)
	require.Empty(t, view.Status.LastError)
}

func TestDue_FollowsIntervalAndScope(t *testing.T) {
	h := newHarness(t)
	due, err := h.service.due(h.ctx)
	require.NoError(t, err)
	require.False(t, due, "nothing runs while export is off")
	h.enable(func(s *Settings) { s.IntervalSeconds = 600 })
	due, err = h.service.due(h.ctx)
	require.NoError(t, err)
	require.True(t, due, "a new target is synchronized right away")
	_, err = h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	due, err = h.service.due(h.ctx)
	require.NoError(t, err)
	require.False(t, due)
	h.clock = h.clock.Add(11 * time.Minute)
	due, err = h.service.due(h.ctx)
	require.NoError(t, err)
	require.True(t, due)
}

func TestReenable_ResendsWithoutReusingEventIDs(t *testing.T) {
	h := newHarness(t)
	h.planner.jobs = []openlineage.JobSpec{job("streams/1", "a")}
	h.enable()
	_, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err)
	h.enable(func(s *Settings) { s.Enabled = false })
	h.enable()
	summary, err := h.service.Reconcile(h.ctx, false)
	require.NoError(t, err, "the clock did not move, yet the new declaration gets its own event ID")
	require.Equal(t, 1, summary.Enqueued)
	rows := h.outbox()
	require.Len(t, rows, 2)
	require.NotEqual(t, rows[0].EventID, rows[1].EventID)
	require.Equal(t, payloadOf(t, rows[0]).RunID, payloadOf(t, rows[1]).RunID)
}
