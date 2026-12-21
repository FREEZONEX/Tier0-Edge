package fleetv2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"backend/internal/bootstrap"
	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/cluster"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/collectionalarmcenter"
	"backend/internal/domain/unsmeta"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"backend/internal/streamexec"
	"backend/internal/svc"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

func TestDataAlarmFieldSchema(t *testing.T) {
	for _, tc := range []struct {
		name, kind, fieldType, state string
		enum                         []any
		enabled, accepted            bool
	}{
		{name: "boolean", kind: collectionalarm.KindState, fieldType: "boolean", state: "false", enabled: true, accepted: true},
		{name: "boolean string", kind: collectionalarm.KindState, fieldType: "boolean", state: `"false"`, enabled: true},
		{name: "safe integer", kind: collectionalarm.KindState, fieldType: "integer", state: "9007199254740991", enabled: true, accepted: true},
		{name: "unsafe integer", kind: collectionalarm.KindState, fieldType: "integer", state: "9007199254740992", enabled: true},
		{name: "integer on number field", kind: collectionalarm.KindState, fieldType: "number", state: "1", enabled: true},
		{name: "string without enum", kind: collectionalarm.KindState, fieldType: "string", state: `"open"`, enabled: true, accepted: true},
		{name: "enum member", kind: collectionalarm.KindState, fieldType: "string", state: `"open"`, enum: []any{"open", "closed"}, enabled: true, accepted: true},
		{name: "enum non-member", kind: collectionalarm.KindState, fieldType: "string", state: `"unknown"`, enum: []any{"open", "closed"}, enabled: true},
		{name: "cleared state", kind: collectionalarm.KindState, fieldType: "string", accepted: true},
		{name: "missing state", kind: collectionalarm.KindState, fieldType: "string", enabled: true},
		{name: "array state", kind: collectionalarm.KindState, fieldType: "array", state: `"open"`, enabled: true},
		{name: "integer rate", kind: collectionalarm.KindRate, fieldType: "integer", enabled: true, accepted: true},
		{name: "number rate", kind: collectionalarm.KindRate, fieldType: "number", enabled: true, accepted: true},
		{name: "string rate", kind: collectionalarm.KindRate, fieldType: "string", enabled: true},
		{name: "number flat", kind: collectionalarm.KindFlat, fieldType: "number", enabled: true, accepted: true},
		{name: "integer flat", kind: collectionalarm.KindFlat, fieldType: "integer", enabled: true, accepted: true},
		{name: "boolean flat", kind: collectionalarm.KindFlat, fieldType: "boolean", enabled: true, accepted: true},
		{name: "string flat", kind: collectionalarm.KindFlat, fieldType: "string", enabled: true, accepted: true},
		{name: "array flat", kind: collectionalarm.KindFlat, fieldType: "array", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := collectionalarm.Rule{Kind: tc.kind, Enabled: tc.enabled, StateValue: json.RawMessage(tc.state)}
			require.Equal(t, tc.accepted, alarmFieldAccepts(rule, unsmeta.Schema{Type: tc.fieldType, Enum: tc.enum}))
		})
	}
}

func TestAlarmOwnerRequest(t *testing.T) {
	for _, tc := range []struct {
		input, want string
	}{
		{`{}`, "node"},
		{`{"streamId":"7"}`, "stream:7"},
		{`{"sourceId":"7"}`, "source:7"},
		{`{"streamId":"7","sourceId":"7"}`, ""},
		{`{"streamId":"0"}`, ""},
		{`{"streamId":null}`, ""},
		{`{"sourceId":7}`, ""},
		{`{"sourceId":"01"}`, ""},
		{`{"sourceId":"9223372036854775808"}`, ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var request alarmRuleScope
			require.NoError(t, json.Unmarshal([]byte(tc.input), &request))
			owner, err := request.owner(false)
			if tc.want == "" {
				require.ErrorIs(t, err, ErrInvalid)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, owner.resourceID())
			if tc.want == "node" {
				_, err := request.owner(true)
				require.ErrorIs(t, err, ErrInvalid)
			}
		})
	}
}

func TestPlatformAlarmNotificationRequestScope(t *testing.T) {
	ctx := context.Background()
	services := &svc.ServiceContext{App: &bootstrap.App{}}
	actor := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"notify.manage": {}}}
	const get, put = "alarmsNotificationsGet", "alarmsNotificationsPut"
	for _, tc := range []struct {
		op, body string
		want     error
	}{
		{get, `{}`, collectionalarmcenter.ErrUnavailable},
		{put, `{"revision":0,"userIds":["1"],"onOpen":true}`, collectionalarmcenter.ErrUnavailable},
		{put, `{"revision":0,"connectorIds":["destination"]}`, cluster.ErrUnauthorized},
		{get, `{"nodeId":"edge-a"}`, ErrInvalid},
		{put, `{"nodeId":"edge-a","revision":0}`, ErrInvalid},
		{put, `{}`, ErrInvalid},
		{get, `null`, ErrInvalid},
	} {
		_, err := dispatchAlarmNotification(ctx, services, actor, tc.op, []byte(tc.body))
		require.ErrorIs(t, err, tc.want, "%s %s", tc.op, tc.body)
	}
	actor.ResourceKeys["system.connector.send"] = struct{}{}
	_, err := dispatchAlarmNotification(ctx, services, actor, put, []byte(`{"revision":0,"connectorIds":["destination"]}`))
	require.ErrorIs(t, err, collectionalarmcenter.ErrUnavailable, "authorized requests reach the availability check")
	actor.ResourceKeys = map[string]struct{}{"cluster.edge.manage": {}}
	_, err = dispatchAlarmNotification(ctx, services, actor, put, []byte(`{"revision":0}`))
	require.ErrorIs(t, err, cluster.ErrUnauthorized)
}

func TestLocalAlarmRules_ActiveBindingScopeAndSharedRevision(t *testing.T) {
	previousDeployment := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.Native
	t.Cleanup(func() { runtimeenv.BuildDeployment = previousDeployment })
	store, _ := testkit.NewTestDB(t)
	registry := repo.NewSourceStreamRepo(store)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const outputID = "current-output"
	const intervalMS = 1000
	_, err := unsmeta.New().Save(ctx, outputID, "collection", 0, unsmeta.Document{
		Name: "Alarm sample output", RecordSchema: &unsmeta.Schema{Type: "object"},
		SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"state": {Type: "integer"}}},
	})
	require.NoError(t, err)
	_, err = unsmeta.New().SaveRecord(ctx, outputID, "point", 0, map[string]any{})
	require.NoError(t, err)
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{},
		Topics:  []streamexec.ProgramTopic{{CollectionID: outputID, Access: "write"}},
		Entries: []streamexec.ProgramEntry{{ID: "request", Kind: "request"}, {ID: "poll", Kind: "interval", IntervalMs: intervalMS}},
	}
	bindings, err := repo.FreezeProgramV2Bindings(ctx, manifest)
	require.NoError(t, err)
	const document = `{"script":"alarm scope fixture"}`
	addStream := func(name string) (repo.Stream, repo.StreamVersion) {
		stream, err := registry.SaveProgramV2(ctx, repo.Stream{Name: name, Model: "program", Document: document}, 0, manifest)
		require.NoError(t, err)
		stream, version, err := registry.StageProgramV2(ctx, stream.ID, stream.Revision, 0, document, manifest, []repo.StreamSourceSnapshot{}, bindings)
		require.NoError(t, err)
		stream, err = registry.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
		require.NoError(t, err)
		return stream, version
	}
	stream, version := addStream("stream-a")
	other, otherVersion := addStream("stream-b")
	source, err := registry.CreateSource(ctx, repo.Source{Name: "source-c", Protocol: "opcua", Document: "{}"})
	require.NoError(t, err)
	rulesDir := filepath.Join(t.TempDir(), "rules")
	edge, err := collectionalarm.OpenWithEventDirectory(rulesDir, "")
	require.NoError(t, err)
	edge.Start(ctx)
	app := &bootstrap.App{AlarmEdge: edge}
	services := &svc.ServiceContext{App: app}
	require.False(t, app.CollectionAlarmCenterReady())

	streamSubject := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}}}
	sourceSubject := contextx.Subject{UserID: 2, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.source": {}, "uns.source.manage": {}}}
	streamScope := alarmRuleScope{StreamID: alarmTestID(stream.ID)}
	sourceScope := alarmRuleScope{SourceID: alarmTestID(source.ID)}
	otherScope := alarmRuleScope{StreamID: alarmTestID(other.ID)}
	dispatch := func(subject contextx.Subject, op string, value any) (any, error) {
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		return dispatchAlarm(contextx.WithSubject(ctx, subject), services, op, raw)
	}
	const get, put = "alarmsLocalRulesGet", "alarmsLocalRulesPut"
	t.Run("local records enforce stream scope and separate read from acknowledgement", func(t *testing.T) {
		app.AlarmCenter = collectionalarmcenter.New(store, nil)
		defer func() { app.AlarmCenter = nil }()
		const list, ack = "alarmsLocalRecordsList", "alarmsLocalRecordsAck"
		event := collectionalarm.Event{ID: "event-local", InstanceID: "event-local", State: collectionalarm.StateOpen, OccurredAt: time.Now().UnixMilli(), Sequence: 1,
			Rule: collectionalarm.Rule{ID: "rule-local", Kind: collectionalarm.KindQuality, Revision: 1, Enabled: true, Severity: collectionalarm.SeverityWarning,
				Binding: collectionalarm.Binding{StreamID: stream.ID, CollectionID: outputID, RecordID: "point", EntryID: "poll"}}}
		require.NoError(t, app.AlarmCenter.DeliverLocal(ctx, event))
		read := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.read": {}}}
		_, err := dispatch(streamSubject, list, streamScope)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		page, err := dispatch(read, list, streamScope)
		require.NoError(t, err)
		records := page.(collectionalarmcenter.ListResult)
		require.Len(t, records.Items, 1)
		require.Equal(t, "stream-a · point", records.Items[0].ObjectName)
		require.Equal(t, "skipped", records.Items[0].DeliveryState)
		otherPage, err := dispatch(read, list, otherScope)
		require.NoError(t, err)
		require.Empty(t, otherPage.(collectionalarmcenter.ListResult).Items)
		query := map[string]any{"streamId": streamScope.StreamID, "instanceId": event.ID}
		_, err = dispatch(read, ack, query)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		read.ResourceKeys["uns.stream.manage"] = struct{}{}
		_, err = dispatch(read, ack, query)
		require.NoError(t, err)
		query["streamId"] = otherScope.StreamID
		_, err = dispatch(read, ack, query)
		require.ErrorIs(t, err, repo.ErrNotFound)
	})
	t.Run("point page isolates shared outputs and locates linked rows", func(t *testing.T) {
		read := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.read": {}}}
		req := alarmReadRequest{alarmRuleScope: streamScope, Points: &alarmPointQuery{Page: 1, Size: 1}}
		_, err := dispatch(streamSubject, get, req)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		for _, item := range []struct {
			id     string
			stream int64
		}{{"pump-01", stream.ID}, {"pump-02", stream.ID}, {"pump-other", other.ID}} {
			db := repo.GetUnsConn(store)
			require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: outputID, ID: item.id, Revision: 1, Data: json.RawMessage(`{"name":"振动","address":"Area_10","tagCode":"PUMP"}`)}).Error)
			now := time.Now().UTC()
			require.NoError(t, db.Create(&repo.UnsSample{CollectionID: outputID, RecordID: item.id, StreamID: strconv.FormatInt(item.stream, 10), Time: now, ReceivedAt: now, Data: json.RawMessage(`{"state":1}`), Quality: "good"}).Error)
		}
		latest := time.Now().UTC().Truncate(time.Millisecond).Add(time.Minute)
		for i, source := range []int64{stream.ID, other.ID} {
			instant := latest.Add(time.Duration(i) * time.Second)
			data := json.RawMessage(`{"value":0}`)
			if i == 1 {
				data = json.RawMessage(`{"value":99}`)
			}
			require.NoError(t, repo.GetUnsConn(store).Create(&repo.UnsSample{CollectionID: outputID, RecordID: "pump-02", StreamID: strconv.FormatInt(source, 10), Time: instant, ReceivedAt: instant, Data: data, Quality: "Good"}).Error)
		}
		req.Points.Locate = "pump-02"
		req.Points.LocateCollectionID = outputID
		for _, term := range []string{"", "振动", "area_", "pump"} {
			req.Points.Search = term
			result, err := dispatch(read, get, req)
			require.NoError(t, err)
			page := result.(map[string]any)["pointPage"].(*repo.AlarmPointPage)
			require.EqualValues(t, 2, page.Total)
			require.Equal(t, 2, page.Page)
			require.Len(t, page.List, 1)
			require.Equal(t, "pump-02", page.List[0].ID)
			var sample struct {
				Data    map[string]int
				Quality string
				Time    int64
			}
			require.NoError(t, json.Unmarshal(page.List[0].LatestSample, &sample))
			require.Equal(t, map[string]int{"value": 0}, sample.Data)
			require.Equal(t, "Good", sample.Quality)
			require.Equal(t, latest.UnixMilli(), sample.Time)
		}
		rules := []collectionalarm.Rule{
			{Binding: collectionalarm.Binding{StreamID: stream.ID, CollectionID: outputID, RecordID: "pump-02"}},
			{Binding: collectionalarm.Binding{StreamID: other.ID, CollectionID: outputID, RecordID: "pump-01"}},
		}
		for configured, want := range map[bool]string{true: "pump-02", false: "pump-01"} {
			q := alarmPointQuery{Page: 2, Size: 1, HasRules: &configured, CollectionID: outputID, Search: "pump"}
			page, err := q.list(ctx, stream.ID, rules)
			require.NoError(t, err)
			require.EqualValues(t, 1, page.Total)
			require.Equal(t, 1, page.Page)
			require.Len(t, page.List, 1)
			require.Equal(t, want, page.List[0].ID)
			q.CollectionID = "other-table"
			page, err = q.list(ctx, stream.ID, rules)
			require.NoError(t, err)
			require.Empty(t, page.List)
		}
		// A bound point with samples only from another Stream has no value here.
		query := alarmPointQuery{Page: 1, Size: 1, Search: "pump-other"}
		bound := []collectionalarm.Rule{{Binding: collectionalarm.Binding{StreamID: stream.ID, CollectionID: outputID, RecordID: "pump-other"}}}
		withoutSample, err := query.list(ctx, stream.ID, bound)
		require.NoError(t, err)
		require.Len(t, withoutSample.List, 1)
		require.Empty(t, withoutSample.List[0].LatestSample)
		req.Points.Search = "%"
		result, err := dispatch(read, get, req)
		require.NoError(t, err)
		require.Empty(t, result.(map[string]any)["pointPage"].(*repo.AlarmPointPage).List)
		raw, err := json.Marshal(req)
		require.NoError(t, err)
		_, err = dispatchPeerAlarm(ctx, services, "alarms.rules.get", "stream:0", raw, cluster.FleetServiceClaims{})
		require.ErrorIs(t, err, ErrInvalid)
		req.Points.Search = "pump-other"
		raw, err = json.Marshal(req)
		require.NoError(t, err)
		peer, err := dispatchPeerAlarm(ctx, services, "alarms.rules.get", "stream:"+strconv.FormatInt(stream.ID, 10), raw, cluster.FleetServiceClaims{})
		require.NoError(t, err)
		require.Empty(t, peer.(map[string]any)["pointPage"].(*repo.AlarmPointPage).List)

		// A newer write in a different version or Stream cannot replace the active value.
		active := strconv.FormatInt(version.ID, 10)
		stamp := latest.Add(-time.Hour)
		require.NoError(t, repo.GetUnsConn(store).Create(&repo.UnsSample{CollectionID: outputID, RecordID: "pump-02", StreamID: strconv.FormatInt(stream.ID, 10), Epoch: active, Time: stamp, ReceivedAt: stamp, Data: json.RawMessage(`{"state":2}`), Quality: "Uncertain"}).Error)
		req.Points = &alarmPointQuery{Page: 1, Size: 10, ActiveVersion: active, SampleStatus: "abnormal", Search: "PUMP"}
		_, err = dispatch(streamSubject, get, req)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		result, err = dispatch(read, get, req)
		require.NoError(t, err)
		overview := result.(map[string]any)["pointPage"].(*repo.AlarmPointPage)
		require.EqualValues(t, 1, overview.Total)
		require.Equal(t, &repo.StreamSampleSummary{ActiveVersion: active, Reported: 1, Abnormal: 1, NotGood: 1}, overview.Summary)
		require.Len(t, overview.List, 1)
		require.Contains(t, string(overview.List[0].LatestSample), "Uncertain")
		req.Points.ActiveVersion = strconv.FormatInt(otherVersion.ID, 10)
		_, err = dispatch(read, get, req)
		require.ErrorIs(t, err, ErrInvalid)
		missing, err := repo.NewUnsMetaRepo(ctx).StreamSamplePage(ctx, stream.ID, version.ID, []string{outputID}, []repo.ExpectedStreamPoint{{CollectionID: outputID, RecordID: "not-yet-created", Address: "ns=3;s=Flow"}}, "", "missing", 1, 1)
		require.NoError(t, err)
		require.Equal(t, 1, missing.Summary.Missing)
		require.Len(t, missing.List, 1)
		require.Equal(t, "not-yet-created", missing.List[0].ID)
		require.Nil(t, missing.List[0].LatestSample)

		for id, quality := range map[string]string{"pump-01": " GoOdLocalOverride ", "pump-empty": "", "pump-bad": "Bad"} {
			db := repo.GetUnsConn(store)
			if id != "pump-01" {
				require.NoError(t, db.Create(&repo.UnsRecord{CollectionID: outputID, ID: id, Revision: 1, Data: json.RawMessage(`{}`)}).Error)
			}
			require.NoError(t, db.Create(&repo.UnsSample{CollectionID: outputID, RecordID: id, StreamID: strconv.FormatInt(stream.ID, 10), Epoch: active, Time: stamp, ReceivedAt: stamp, Data: json.RawMessage(`{"state":2}`), Quality: quality}).Error)
		}
		req.Points = &alarmPointQuery{Page: 2, Size: 2, ActiveVersion: active, SampleStatus: "notGood", Search: "PUMP"}
		result, err = dispatch(read, get, req)
		require.NoError(t, err)
		overview = result.(map[string]any)["pointPage"].(*repo.AlarmPointPage)
		require.EqualValues(t, 3, overview.Total)
		require.Equal(t, &repo.StreamSampleSummary{ActiveVersion: active, Reported: 4, Abnormal: 2, NotGood: 3}, overview.Summary)
		require.Len(t, overview.List, 1)
		require.Equal(t, "pump-empty", overview.List[0].ID)
		combined, err := repo.NewUnsMetaRepo(ctx).StreamSamplePage(ctx, stream.ID, version.ID, []string{outputID}, []repo.ExpectedStreamPoint{{CollectionID: outputID, RecordID: "not-yet-created"}}, "", "notGood", 1, 1)
		require.NoError(t, err)
		require.EqualValues(t, 4, combined.Total)
		require.Equal(t, 4, combined.Summary.NotGood)
		require.Equal(t, 1, combined.Summary.Missing)
		require.Len(t, combined.List, 1)
		require.Equal(t, "not-yet-created", combined.List[0].ID)
		req.Points.SampleStatus = "unknown"
		_, err = dispatch(read, get, req)
		require.ErrorIs(t, err, ErrInvalid)
	})

	for _, kind := range []string{
		collectionalarm.KindState, collectionalarm.KindRate, collectionalarm.KindStale, collectionalarm.KindFlat, collectionalarm.KindFrequency,
	} {
		_, err := dispatch(streamSubject, put, alarmRuleRequest{
			alarmRuleScope: streamScope, Rule: collectionalarm.Rule{Kind: kind, Binding: collectionalarm.Binding{StreamID: stream.ID}},
		})
		require.ErrorIs(t, err, cluster.ErrUnauthorized, "data alarm writes also require UNS read permission")
	}
	evaluator := permission.New(ctx)
	for _, route := range []struct{ path, key string }{
		{"/api/core/v2/fleet/alarms/local/rules/get", "uns.source"},
		{"/api/core/v2/fleet/alarms/local/rules/put", "uns.source.manage"},
	} {
		allowed, key, err := evaluator.Allow(ctx, sourceSubject, "api", http.MethodPost, route.path)
		require.NoError(t, err)
		require.True(t, allowed)
		require.Equal(t, route.key, key)
	}
	_, err = dispatch(sourceSubject, get, streamScope)
	require.ErrorIs(t, err, cluster.ErrUnauthorized)
	_, err = dispatch(streamSubject, get, sourceScope)
	require.ErrorIs(t, err, cluster.ErrUnauthorized)
	for _, notSession := range []contextx.Subject{
		{UserID: 1, AuthType: "apiKey", APIKeyID: 19, ResourceKeys: streamSubject.ResourceKeys},
		{UserID: 1, AuthType: "session", MCPRestricted: true, ResourceKeys: streamSubject.ResourceKeys},
	} {
		_, err = dispatch(notSession, get, streamScope)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
	}
	newRule := collectionalarm.Rule{
		Kind: collectionalarm.KindStreamExecution, Enabled: true, Severity: collectionalarm.SeverityWarning,
		Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID, EntryID: "request"},
	}
	var createRevision int64
	t.Run("Stream access covers rules, points and node-wide stale markers", func(t *testing.T) {
		member, err := repo.NewIAMRepo(ctx).CreateUser(ctx, repo.UserCreate{UserName: "alarm-engineer", Password: "test-password", RoleID: repo.SystemRoleOperatorID, Status: 1})
		require.NoError(t, err)
		operator := contextx.Subject{AuthType: "session", UserID: member["userId"].(int64), ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}, "uns.read": {}}}
		id := strconv.FormatInt(stream.ID, 10)
		policy, err := repo.SaveStreamAccess(ctx, repo.FleetEngineerLocalNode, id, 0, []repo.StreamPrincipal{{PrincipalType: "user", PrincipalID: "1"}})
		require.NoError(t, err)
		_, err = dispatch(operator, get, streamScope)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		_, err = dispatch(operator, get, alarmReadRequest{alarmRuleScope: streamScope, Points: &alarmPointQuery{Page: 1, Size: 1}})
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		_, err = dispatch(operator, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: newRule})
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		_, err = dispatch(operator, get, otherScope)
		require.NoError(t, err)
		_, err = dispatch(streamSubject, get, streamScope)
		require.NoError(t, err)
		// The aggregate request and a write without an outer owner use the
		// authenticated center's node ACL, not the Edge's local directory.
		const peer = "edge-alarm-test"
		require.NoError(t, store.CommonDB().Exec("INSERT INTO iam_stream_access(node_id,stream_id,revision,principals) SELECT ?,stream_id,revision,principals FROM iam_stream_access WHERE node_id=? AND stream_id=?", peer, repo.FleetEngineerLocalNode, stream.ID).Error)
		require.ErrorIs(t, authorizeAlarmRuleWrite(ctx, operator, peer, newRule), cluster.ErrUnauthorized)
		require.NoError(t, authorizeAlarmRuleWrite(ctx, operator, "other-edge", newRule))
		nodeSnapshot := func() alarmRuleSnapshot {
			return alarmRuleSnapshot{
				Items: []collectionalarm.Rule{{ID: "private", Kind: collectionalarm.KindStreamExecution, Binding: collectionalarm.Binding{StreamID: stream.ID}},
					{ID: "visible", Kind: collectionalarm.KindStreamExecution, Binding: collectionalarm.Binding{StreamID: other.ID}},
					{ID: "source", Kind: collectionalarm.KindSourceWatch, Binding: collectionalarm.Binding{SourceID: source.ID}}},
				Stale: []string{"private", "visible", "source"}}
		}
		snapshot := nodeSnapshot()
		require.NoError(t, snapshot.filterNodeRules(ctx, operator, peer))
		require.Len(t, snapshot.Items, 1)
		require.Equal(t, "visible", snapshot.Items[0].ID)
		require.Equal(t, []string{"visible"}, snapshot.Stale)
		snapshot = nodeSnapshot()
		require.NoError(t, snapshot.filterNodeRules(ctx, sourceSubject, peer))
		require.Len(t, snapshot.Items, 1)
		require.Equal(t, "source", snapshot.Items[0].ID)
		require.Equal(t, []string{"source"}, snapshot.Stale)
		_, err = repo.SaveStreamAccess(ctx, repo.FleetEngineerLocalNode, id, policy.Revision, []repo.StreamPrincipal{})
		require.NoError(t, err)
		_, err = dispatch(operator, get, streamScope)
		require.NoError(t, err)
	})
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, Rule: newRule})
	require.ErrorIs(t, err, ErrInvalid)
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: otherScope, ExpectedRevision: &createRevision, Rule: newRule})
	require.ErrorIs(t, err, ErrInvalid)
	badRule := newRule
	badRule.Enabled = false
	badRule.Binding.VersionID++
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: badRule})
	require.ErrorIs(t, err, repo.ErrConflict)
	badRule = newRule
	badRule.Binding.EntryID = "not-on-active-version"
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: badRule})
	require.ErrorIs(t, err, ErrInvalid)
	result, err := dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: newRule})
	require.NoError(t, err)
	saved := result.(collectionalarm.Rule)
	require.EqualValues(t, 1, saved.Revision)

	sourceRule := collectionalarm.Rule{
		Kind: collectionalarm.KindSourceWatch, Enabled: true, Severity: collectionalarm.SeverityWarning,
		Binding: collectionalarm.Binding{SourceID: source.ID},
	}
	_, err = dispatch(sourceSubject, put, alarmRuleRequest{alarmRuleScope: sourceScope, ExpectedRevision: &createRevision, Rule: sourceRule})
	require.NoError(t, err)
	result, err = dispatch(streamSubject, get, streamScope)
	require.NoError(t, err)
	require.Equal(t, []collectionalarm.Rule{saved}, result.(map[string]any)["items"])
	result, err = dispatch(streamSubject, get, otherScope)
	require.NoError(t, err)
	require.Empty(t, result.(map[string]any)["items"])

	raw, err := json.Marshal(streamScope)
	require.NoError(t, err)
	_, err = dispatchPeerAlarm(ctx, services, "alarms.rules.get", "stream:"+strconv.FormatInt(other.ID, 10), raw, cluster.FleetServiceClaims{})
	require.ErrorIs(t, err, ErrInvalid, "an authenticated owner token is not valid with a different payload")
	result, err = dispatchPeerAlarm(ctx, services, "alarms.rules.get", "stream:"+strconv.FormatInt(stream.ID, 10), raw, cluster.FleetServiceClaims{})
	require.NoError(t, err)
	require.Equal(t, []collectionalarm.Rule{saved}, result.(map[string]any)["items"])
	result, err = dispatchPeerAlarm(ctx, services, "alarms.rules.get", "node", []byte(`{}`), cluster.FleetServiceClaims{})
	require.NoError(t, err)
	require.Len(t, result.(map[string]any)["items"], 2)

	edge.SetActiveStreams([]collectionalarm.Binding{saved.Binding})
	edge.ObserveRuntime(collectionalarm.KindStreamExecution, saved.Binding, true, "alarm-run", "executionFailed", time.Now())
	require.Eventually(t, edge.HasPending, time.Second, 10*time.Millisecond)
	require.Empty(t, edge.Pending(1)[0].Target, "standalone evaluation needs no Fleet connection")
	identityDir := t.TempDir()
	connectionFile := filepath.Join(identityDir, "connection.json")
	app.Cluster = cluster.New(ctx, config.ClusterConf{CollaborationEnabled: true, IdentityDir: identityDir}, config.DataIngestConf{}, nil)
	require.NoError(t, os.WriteFile(connectionFile, []byte(`{"centerId":"center-a","nodeId":"edge"}`), 0600))
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &saved.Revision, Rule: saved})
	require.NoError(t, err)
	require.Len(t, edge.PendingFor("center-a:edge", 10), 1)
	require.NoError(t, os.WriteFile(connectionFile, []byte(`{"centerId":"center-b","nodeId":"edge"}`), 0600))
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &saved.Revision, Rule: saved})
	require.NoError(t, err)
	require.Empty(t, edge.PendingFor("center-b:edge", 10))
	require.Len(t, edge.PendingFor("center-a:edge", 10), 1)
	changed := saved
	changed.Binding.StreamID, changed.Binding.VersionID = other.ID, otherVersion.ID
	changed.Enabled = false
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: otherScope, ExpectedRevision: &saved.Revision, Rule: changed})
	require.ErrorIs(t, err, repo.ErrConflict)
	changed = saved
	changed.Severity = collectionalarm.SeverityCritical
	_, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: changed})
	require.ErrorIs(t, err, repo.ErrConflict)
	changed.Enabled = false
	edge.SetActiveStreams(nil)
	result, err = dispatch(streamSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &saved.Revision, Rule: changed})
	require.NoError(t, err)
	updated := result.(collectionalarm.Rule)
	require.EqualValues(t, 2, updated.Revision)
	reopened, err := collectionalarm.OpenWithEventDirectory(rulesDir, "")
	require.NoError(t, err)
	persisted, exists := reopened.Rule(updated.ID)
	require.True(t, exists)
	require.Equal(t, updated, persisted)

	// The former Sample output is no longer in the active manifest. The owner
	// can still disable or clear the saved condition, but cannot edit its value.
	staleState, err := edge.Put(collectionalarm.Rule{
		Kind: collectionalarm.KindState, Enabled: true, Severity: collectionalarm.SeverityWarning,
		Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID, EntryID: "request",
			CollectionID: "old-output", RecordID: "point", Field: "state"},
		StateValue: json.RawMessage(`1`), ExpectedIntervalMS: intervalMS,
	}, 0)
	require.NoError(t, err)
	dataSubject := contextx.Subject{UserID: 1, AuthType: "session",
		ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}, "uns.read": {}}}
	staleState.Enabled = false
	staleState.StateValue = json.RawMessage(`2`)
	staleState.ExpectedIntervalMS = 55
	_, err = dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &staleState.Revision, Rule: staleState})
	require.ErrorIs(t, err, ErrInvalid)
	staleState.StateValue = json.RawMessage(`1.0`)
	result, err = dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &staleState.Revision, Rule: staleState})
	require.NoError(t, err)
	staleState = result.(collectionalarm.Rule)
	require.Equal(t, json.RawMessage(`1`), staleState.StateValue)
	require.EqualValues(t, intervalMS, staleState.ExpectedIntervalMS)
	staleState.StateValue = nil
	result, err = dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &staleState.Revision, Rule: staleState})
	require.NoError(t, err)
	require.Empty(t, result.(collectionalarm.Rule).StateValue)

	for _, entry := range []struct {
		id       string
		interval int64
	}{{id: "poll", interval: intervalMS}, {id: "request"}} {
		for _, kind := range []string{collectionalarm.KindState, collectionalarm.KindRate} {
			preset := collectionalarm.Rule{Kind: kind, Enabled: true, Severity: collectionalarm.SeverityWarning,
				ExpectedIntervalMS: 55, Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID,
					EntryID: entry.id, CollectionID: outputID, RecordID: "point", Field: "state"}}
			if kind == collectionalarm.KindState {
				preset.StateValue = json.RawMessage(`1`)
			} else {
				rate := 2.5
				preset.RateLimit = &rate
			}
			result, err := dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: preset})
			require.NoError(t, err)
			require.Equal(t, entry.interval, result.(collectionalarm.Rule).ExpectedIntervalMS, "entry %s %s", entry.id, kind)
		}
		for _, kind := range []string{collectionalarm.KindStale, collectionalarm.KindFlat, collectionalarm.KindFrequency} {
			periodicOnly := kind != collectionalarm.KindStale
			preset := collectionalarm.Rule{Kind: kind, Enabled: true, Severity: collectionalarm.SeverityWarning,
				Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID,
					EntryID: entry.id, CollectionID: outputID, RecordID: "point", Field: "state"}}
			if kind == collectionalarm.KindFrequency {
				tolerance := 0.0
				preset.FrequencyTolerancePercent = &tolerance
			} else {
				preset.DelayMS = 3000
			}
			if entry.interval == 0 && periodicOnly {
				// A caller-provided cadence cannot make an event entry periodic.
				preset.ExpectedIntervalMS = intervalMS
				_, err := dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: preset})
				require.ErrorIs(t, err, ErrInvalid)
				continue
			}
			result, err := dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: preset})
			require.NoError(t, err)
			savedPreset := result.(collectionalarm.Rule)
			if periodicOnly {
				require.Equal(t, entry.interval, savedPreset.ExpectedIntervalMS)
			} else {
				require.Zero(t, savedPreset.ExpectedIntervalMS)
			}
			require.Equal(t, preset.FrequencyTolerancePercent, savedPreset.FrequencyTolerancePercent)
		}
	}
	t.Run("assigning a connector requires send permission in addition to rule access", func(t *testing.T) {
		const id = "2e2aa651-5ded-4834-aa11-1b063f09acf3"
		require.NoError(t, repo.NewConnectorRepo(store).Save(ctx, repo.Connector{
			ID: id, Name: "fixture", Revision: 1, Kind: "teams", Enabled: true, SealedConfig: []byte("unused"),
		}))
		point := collectionalarm.Rule{Kind: collectionalarm.KindQuality, Enabled: true, Severity: collectionalarm.SeverityWarning,
			Binding:    collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID, EntryID: "poll", CollectionID: outputID, RecordID: "point"},
			Recipients: &collectionalarm.Recipients{Mode: "custom", ConnectorIDs: []string{id}}}
		req := alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: point}
		_, err := dispatch(dataSubject, put, req)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		require.ErrorIs(t, authorizeAlarmRuleWrite(ctx, dataSubject, "edge", point), cluster.ErrUnauthorized)

		sender := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
			"uns.stream": {}, "uns.stream.manage": {}, "uns.read": {}, "system.connector.send": {},
		}}
		result, err := dispatch(sender, put, req)
		require.NoError(t, err)
		saved := result.(collectionalarm.Rule)
		require.Equal(t, point.Recipients, saved.Recipients)
		saved.Recipients = nil
		saved.Severity = collectionalarm.SeverityCritical
		result, err = dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &saved.Revision, Rule: saved})
		require.NoError(t, err)
		require.Equal(t, point.Recipients, result.(collectionalarm.Rule).Recipients, "omitting the audience preserves routing")

		require.NoError(t, req.prepare(ctx, "edge"))
		raw, err := json.Marshal(req)
		require.NoError(t, err)
		require.NotContains(t, string(raw), id)
		require.NotContains(t, string(raw), "connectorIds")
	})
	t.Run("local and Fleet edit the same point with separate recipient directories", func(t *testing.T) {
		local := &collectionalarm.Recipients{Mode: "custom", UserIDs: []string{"1"}}
		point := collectionalarm.Rule{Kind: collectionalarm.KindQuality, Enabled: true, Severity: collectionalarm.SeverityWarning,
			Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID, EntryID: "request", CollectionID: outputID, RecordID: "point"}, Recipients: local}
		result, err := dispatch(dataSubject, put, alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &createRevision, Rule: point})
		require.NoError(t, err)
		saved := result.(collectionalarm.Rule)
		require.Equal(t, local, saved.Recipients)
		require.Empty(t, saved.LocalAudience)
		remote := &collectionalarm.Recipients{Mode: "custom", GroupIDs: []string{"55"}}
		saved.Recipients = remote
		req := alarmRuleRequest{alarmRuleScope: streamScope, ExpectedRevision: &saved.Revision, Rule: saved}
		require.NoError(t, req.prepare(ctx, "edge"))
		raw, err := json.Marshal(req)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "groupIds")
		result, err = dispatchPeerAlarm(ctx, services, "alarms.rules.put", "stream:"+strconv.FormatInt(stream.ID, 10), raw, cluster.FleetServiceClaims{})
		require.NoError(t, err)
		fromPeer := result.(collectionalarm.Rule)
		require.Empty(t, fromPeer.LocalAudience)
		result, err = publicRule(ctx, "edge", fromPeer, nil)
		require.NoError(t, err)
		require.Equal(t, remote, result.(collectionalarm.Rule).Recipients)
		result, err = dispatch(dataSubject, get, streamScope)
		require.NoError(t, err)
		var found bool
		for _, r := range result.(map[string]any)["items"].([]collectionalarm.Rule) {
			if r.ID == saved.ID {
				require.Equal(t, local, r.Recipients)
				found = true
			}
		}
		require.True(t, found)
		_, err = dispatch(dataSubject, put, req)
		require.ErrorIs(t, err, ErrInvalid, "a public caller cannot supply a peer reference")
	})

	t.Run("batch covers every filtered page with one atomic revision check", func(t *testing.T) {
		db := repo.GetUnsConn(store)
		require.NoError(t, db.Exec(`INSERT INTO public.uns_record(collection_id,id,data,revision,created_at,updated_at)
   SELECT ?, 'batch-'||i, '{}'::jsonb, 1, 1, 1 FROM generate_series(1,10000) i`, outputID).Error)
		require.NoError(t, db.Exec(`INSERT INTO public.uns_sample(collection_id,record_id,stream_id,time,received_at,data,quality)
   SELECT ?, 'batch-'||i, ?, now(),now(),'{"state":0}'::jsonb,'Good' FROM generate_series(1,10000) i`, outputID, strconv.FormatInt(other.ID, 10)).Error)
		directory := filepath.Join(t.TempDir(), "batch")
		local, err := collectionalarm.OpenWithEventDirectory(directory, "")
		require.NoError(t, err)
		isolated := &svc.ServiceContext{App: &bootstrap.App{AlarmEdge: local}}
		batch := pointBatch{Kind: "pointBatch", EntryID: "poll", VersionID: otherVersion.ID, All: true, Search: "batch-"}
		send := func(actor contextx.Subject) (any, error) {
			raw, err := json.Marshal(map[string]any{"streamId": strconv.FormatInt(other.ID, 10), "expectedRevision": 0, "rule": batch})
			require.NoError(t, err)
			return dispatchAlarm(contextx.WithSubject(ctx, actor), isolated, put, raw)
		}
		_, err = send(streamSubject)
		require.ErrorIs(t, err, cluster.ErrUnauthorized)
		writer := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.stream.manage": {}, "uns.read": {}}}
		start := time.Now()
		result, err := send(writer)
		require.NoError(t, err)
		plan := result.(batchPreview)
		require.Len(t, plan.Groups, 1)
		require.Equal(t, 10000, plan.Groups[0].Create)
		require.Empty(t, local.Rules())
		t.Log("preview 10000", time.Since(start))
		high := 50.0
		batch.Snapshot, batch.Group, batch.High, batch.Severity = plan.Snapshot, &plan.Groups[0].Group, &high, "warning"
		batch.Keys = [][2]string{{outputID, "batch-10000"}}
		_, err = send(writer)
		require.ErrorIs(t, err, repo.ErrConflict)
		require.Empty(t, local.Rules())
		batch.Keys = nil
		start = time.Now()
		_, err = send(writer)
		require.NoError(t, err)
		t.Log("apply 10000", time.Since(start))
		reopened, err := collectionalarm.OpenWithEventDirectory(directory, "")
		require.NoError(t, err)
		require.Len(t, reopened.Rules(), 10000)
		_, err = send(writer)
		require.ErrorIs(t, err, repo.ErrConflict)
		configured := true
		page, err := (alarmPointQuery{HasRules: &configured, Search: "batch-", Page: 100, Size: 100}).list(ctx, other.ID, local.Rules())
		require.NoError(t, err)
		require.EqualValues(t, 10000, page.Total)
		require.Len(t, page.List, 100)
	})
}

func TestAlarmBinding_PeriodicSourceDependency(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	registry := repo.NewSourceStreamRepo(store)
	ctx := context.Background()
	makeSource := func(name, protocol, role string) repo.Source {
		doc, err := json.Marshal(map[string]string{"protocol": protocol, "role": role})
		require.NoError(t, err)
		source, err := registry.CreateSource(ctx, repo.Source{Name: name, Protocol: protocol, Document: string(doc)})
		require.NoError(t, err)
		require.NoError(t, registry.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", nil))
		return source
	}
	source := makeSource("Timer input", "opcua", "client")
	other := makeSource("Unrelated input", "opcua", "client")
	server := makeSource("Server input", "opcua", "server")
	unsupported := makeSource("Unsupported input", "http-api", "client")
	const outputID = "timer-output"
	_, err := unsmeta.New().Save(ctx, outputID, "collection", 0, unsmeta.Document{
		Name: "Timer output", RecordSchema: &unsmeta.Schema{Type: "object"},
		SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}},
	})
	require.NoError(t, err)
	_, err = unsmeta.New().SaveRecord(ctx, outputID, "point", 0, map[string]any{})
	require.NoError(t, err)
	const periodMS = 1000
	const resourceRef = "opcua:ns=2;s=temperature"
	manifest := streamexec.ProgramManifest{
		Topics:  []streamexec.ProgramTopic{{CollectionID: outputID, Access: "write"}},
		Entries: []streamexec.ProgramEntry{{ID: "poll", Kind: "interval", IntervalMs: periodMS}, {ID: "request", Kind: "request"}},
	}
	var snapshots []repo.StreamSourceSnapshot
	for _, input := range []struct {
		source repo.Source
		refs   []string
	}{{source, []string{resourceRef}}, {server, []string{resourceRef}}, {unsupported, []string{}}} {
		id := strconv.FormatInt(input.source.ID, 10)
		manifest.Sources = append(manifest.Sources, streamexec.ProgramSource{ID: id, Resources: input.refs})
		snapshots = append(snapshots, repo.StreamSourceSnapshot{Alias: id, SourceID: input.source.ID,
			ConfigRevision: input.source.ConfigRevision, Resources: input.refs})
	}
	bindings, err := repo.FreezeProgramV2Bindings(ctx, manifest)
	require.NoError(t, err)
	const document = `{"script":"periodic source alarm fixture"}`
	stream, err := registry.SaveProgramV2(ctx, repo.Stream{Name: "Periodic source fixture", Model: "program", Document: document}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := registry.StageProgramV2(ctx, stream.ID, stream.Revision, 0, document, manifest, snapshots, bindings)
	require.NoError(t, err)
	stream, err = registry.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	base := collectionalarm.Rule{Kind: collectionalarm.KindMissing, Enabled: true, Severity: collectionalarm.SeverityWarning,
		ExpectedIntervalMS: periodMS, Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID,
			EntryID: "poll", CollectionID: outputID, RecordID: "point", Field: "value"}}
	for _, tc := range []struct {
		name   string
		mutate func(*collectionalarm.Rule)
	}{
		{"undeclared source", func(rule *collectionalarm.Rule) { rule.Binding.SourceID = other.ID }},
		{"server source", func(rule *collectionalarm.Rule) { rule.Binding.SourceID = server.ID }},
		{"unsupported protocol", func(rule *collectionalarm.Rule) { rule.Binding.SourceID = unsupported.ID }},
		{"nonperiodic entry", func(rule *collectionalarm.Rule) { rule.Binding.EntryID = "request" }},
		{"protocol point", func(rule *collectionalarm.Rule) { rule.Binding.ResourceRef = resourceRef }},
		{"incorrect period", func(rule *collectionalarm.Rule) { rule.ExpectedIntervalMS++ }},
		{"missing Sample field", func(rule *collectionalarm.Rule) { rule.Binding.Field = "" }},
		{"unknown Sample field", func(rule *collectionalarm.Rule) { rule.Binding.Field = "other" }},
		{"other rule kind", func(rule *collectionalarm.Rule) { rule.Kind = collectionalarm.KindQuality }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := base
			rule.Binding.SourceID = source.ID
			tc.mutate(&rule)
			require.ErrorIs(t, validateAlarmBinding(ctx, &rule), ErrInvalid)
		})
	}
	noSource := base
	require.NoError(t, validateAlarmBinding(ctx, &noSource))
	require.Zero(t, noSource.Binding.SourceID, "an undeclared choice must stay empty even if only one Source is eligible")
	edge, err := collectionalarm.OpenWithEventDirectory(filepath.Join(t.TempDir(), "rules"), "")
	require.NoError(t, err)
	owner := alarmOwner{streamID: stream.ID}
	var createRevision int64
	base.Binding.SourceID = source.ID
	result, err := applyAlarmRule(ctx, edge, alarmRuleRequest{ExpectedRevision: &createRevision, Rule: base}, owner, "")
	require.NoError(t, err)
	saved := result
	require.Equal(t, source.ID, saved.Binding.SourceID)
	require.Empty(t, saved.Binding.ResourceRef)
	stream, replacement, err := registry.StageProgramV2(ctx, stream.ID, stream.Revision, 0, document, manifest, snapshots, bindings)
	require.NoError(t, err)
	stream, err = registry.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, replacement.ID)
	require.NoError(t, err)
	require.NotEqual(t, saved.Binding.VersionID, stream.ActiveVersion)
	require.ErrorIs(t, validateAlarmBinding(ctx, &saved), repo.ErrConflict)
	saved.Enabled = false
	result, err = applyAlarmRule(ctx, edge, alarmRuleRequest{ExpectedRevision: &saved.Revision, Rule: saved}, owner, "")
	require.NoError(t, err)
	require.Equal(t, source.ID, result.Binding.SourceID)
	require.False(t, result.Enabled)

	// The standard OPC UA collector publishes a source-event entry even when
	// its deployed acquisition method is explicit polling.
	manifest.Entries = append(manifest.Entries, streamexec.ProgramEntry{
		ID: "collect", Kind: "source-event", SourceID: strconv.FormatInt(source.ID, 10), ResourceRefs: []string{resourceRef},
	})
	for _, method := range []string{"poll", "subscribe", ""} {
		acquisition := map[string]any{"samplingIntervalMs": 1600}
		if method != "" {
			acquisition["method"] = method
		}
		document, err := json.Marshal(map[string]any{
			"script": map[string]any{"code": "exports.collect = () => []", "timeoutMs": 1000},
			"sources": []map[string]any{{
				"alias": "sensor", "sourceId": strconv.FormatInt(source.ID, 10), "configRevision": source.ConfigRevision,
				"resources": []string{resourceRef}, "acquisition": acquisition,
			}},
		})
		require.NoError(t, err)
		stream.Document = string(document)
		stream, err = registry.SaveProgramV2(ctx, stream, stream.Revision, manifest)
		require.NoError(t, err)
		stream, version, err = registry.StageProgramV2(ctx, stream.ID, stream.Revision, 0, string(document), manifest, snapshots, bindings)
		require.NoError(t, err)
		stream, err = registry.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
		require.NoError(t, err)
		for _, kind := range []string{collectionalarm.KindFlat, collectionalarm.KindFrequency} {
			configured := collectionalarm.Rule{
				Kind: kind, Enabled: true, Severity: collectionalarm.SeverityWarning,
				Binding: collectionalarm.Binding{StreamID: stream.ID, VersionID: version.ID, EntryID: "collect",
					CollectionID: outputID, RecordID: "point", Field: "value"},
			}
			if kind == collectionalarm.KindFlat {
				configured.DelayMS = 3000
			} else {
				tolerance := 20.0
				configured.FrequencyTolerancePercent = &tolerance
			}
			item, err := applyAlarmRule(ctx, edge, alarmRuleRequest{ExpectedRevision: &createRevision, Rule: configured}, owner, "")
			if method != "poll" {
				require.ErrorIs(t, err, ErrInvalid, "%s has no confirmed Sample cadence", method)
				continue
			}
			require.NoError(t, err)
			require.EqualValues(t, 1600, item.ExpectedIntervalMS)
		}
	}
}

func alarmTestID(id int64) json.RawMessage {
	return json.RawMessage(strconv.Quote(strconv.FormatInt(id, 10)))
}

func TestFleetAlarmRecordListAndAckEnforceStreamAccess(t *testing.T) {
	previousDeployment := runtimeenv.BuildDeployment
	runtimeenv.BuildDeployment = runtimeenv.Native
	t.Cleanup(func() { runtimeenv.BuildDeployment = previousDeployment })
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	require.NoError(t, store.MigrateCollectionAlarmCenter(ctx))
	center := collectionalarmcenter.New(store, nil)

	const node = "edge-record-acl"
	member, err := repo.NewIAMRepo(ctx).CreateUser(ctx, repo.UserCreate{
		UserName: "alarm-record-operator", Password: "test-password", RoleID: repo.SystemRoleOperatorID, Status: 1,
	})
	require.NoError(t, err)
	operatorID := member["userId"].(int64)
	require.NoError(t, store.CommonDB().Exec(
		"INSERT INTO iam_stream_access(node_id,stream_id,revision,principals) VALUES (?,?,1,?::jsonb)",
		node, "101", `[{"principalType":"user","principalId":"1"}]`,
	).Error)

	now := time.Now().UnixMilli()
	hiddenRule := collectionalarm.Rule{
		ID: "rule-hidden", Revision: 1, Kind: collectionalarm.KindStreamExecution, Enabled: true,
		Severity: collectionalarm.SeverityWarning, Binding: collectionalarm.Binding{StreamID: 101},
	}
	visibleRule := collectionalarm.Rule{
		ID: "rule-visible", Revision: 1, Kind: collectionalarm.KindStreamExecution, Enabled: true,
		Severity: collectionalarm.SeverityWarning, Binding: collectionalarm.Binding{StreamID: 102},
	}
	sourceRule := collectionalarm.Rule{
		ID: "rule-source", Revision: 1, Kind: collectionalarm.KindSourceWatch, Enabled: true,
		Severity: collectionalarm.SeverityWarning, Binding: collectionalarm.Binding{SourceID: 9},
	}
	_, err = center.Ingest(ctx, node, []collectionalarm.Event{
		{ID: "ev-hidden", InstanceID: "ev-hidden", State: collectionalarm.StateOpen, Rule: hiddenRule, OccurredAt: now, Sequence: 1},
		{ID: "ev-visible", InstanceID: "ev-visible", State: collectionalarm.StateOpen, Rule: visibleRule, OccurredAt: now + 1, Sequence: 1},
		{ID: "ev-source", InstanceID: "ev-source", State: collectionalarm.StateOpen, Rule: sourceRule, OccurredAt: now + 2, Sequence: 1},
	})
	require.NoError(t, err)

	operator := contextx.Subject{
		AuthType: "session", UserID: operatorID,
		ResourceKeys: map[string]struct{}{"cluster.edge.manage": {}, "uns.stream": {}, "uns.source": {}},
	}
	streamOnly := contextx.Subject{
		AuthType: "session", UserID: operatorID,
		ResourceKeys: map[string]struct{}{"cluster.edge.manage": {}, "uns.stream": {}},
	}
	noUNS := contextx.Subject{
		AuthType: "session", UserID: operatorID,
		ResourceKeys: map[string]struct{}{"cluster.edge.manage": {}},
	}
	admin := contextx.Subject{
		AuthType: "session", UserID: 1,
		ResourceKeys: map[string]struct{}{"cluster.edge.manage": {}, "uns.stream": {}, "uns.source": {}},
	}

	_, err = alarmRecordListAccess(ctx, operator, node, collectionalarmcenter.ListFilter{StreamID: 101})
	require.ErrorIs(t, err, cluster.ErrUnauthorized)
	_, err = alarmRecordListAccess(ctx, noUNS, node, collectionalarmcenter.ListFilter{StreamID: 102})
	require.ErrorIs(t, err, cluster.ErrUnauthorized)

	access, err := alarmRecordListAccess(ctx, operator, node, collectionalarmcenter.ListFilter{})
	require.NoError(t, err)
	list, err := center.List(ctx, node, collectionalarmcenter.ListFilter{Access: access})
	require.NoError(t, err)
	require.EqualValues(t, 2, list.Total)
	require.ElementsMatch(t, []string{"ev-visible", "ev-source"}, []string{list.Items[0].InstanceID, list.Items[1].InstanceID})

	adminAccess, err := alarmRecordListAccess(ctx, admin, node, collectionalarmcenter.ListFilter{})
	require.NoError(t, err)
	adminList, err := center.List(ctx, node, collectionalarmcenter.ListFilter{Access: adminAccess})
	require.NoError(t, err)
	require.EqualValues(t, 3, adminList.Total)

	require.ErrorIs(t, authorizeAlarmRecordAccess(ctx, operator, node, hiddenRule), cluster.ErrUnauthorized)
	require.NoError(t, authorizeAlarmRecordAccess(ctx, operator, node, visibleRule))
	require.NoError(t, authorizeAlarmRecordAccess(ctx, operator, node, sourceRule))
	require.ErrorIs(t, authorizeAlarmRecordAccess(ctx, streamOnly, node, sourceRule), cluster.ErrUnauthorized)
	require.ErrorIs(t, authorizeAlarmRecordAccess(ctx, noUNS, node, visibleRule), cluster.ErrUnauthorized)
	require.NoError(t, authorizeAlarmRecordAccess(ctx, admin, node, hiddenRule))
}

func TestPointBatchGroupsAndReplacement(t *testing.T) {
	b := collectionalarm.Binding{StreamID: 1, VersionID: 2, EntryID: "poll"}
	docs := map[string]unsmeta.Document{"t": {SampleSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}, "run": {Type: "boolean"}}}}}
	points := []repo.AlarmPoint{{ID: "a", CollectionID: "t", Data: json.RawMessage(`{"unit":"bar"}`)}, {ID: "b", CollectionID: "t", Data: json.RawMessage(`{"unit":"kPa"}`)}}
	saved := collectionalarm.Rule{ID: "saved", Kind: collectionalarm.KindState, Binding: b, Revision: 3, Severity: "critical", StateValue: json.RawMessage("true")}
	saved.Binding.CollectionID, saved.Binding.RecordID, saved.Binding.Field = "t", "b", "run"
	q := pointBatch{}
	run := func() (batchPreview, []collectionalarm.Rule, error) {
		return q.plan(b, repo.StreamRolloutBinding{}, 1000, points, docs, []collectionalarm.Rule{saved})
	}
	plan, _, err := run()
	require.NoError(t, err)
	require.Len(t, plan.Groups, 3)
	q.Snapshot = plan.Snapshot
	q.Group = &pointGroup{Kind: "state", Field: "run"}
	q.State = new(bool)
	q.Severity = "warning"
	_, rules, err := run()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, "a", rules[0].Binding.RecordID)
	require.JSONEq(t, "false", string(rules[0].StateValue))
	q.Replace = true
	_, rules, err = run()
	require.NoError(t, err)
	require.Len(t, rules, 2)
	require.False(t, rules[1].Enabled)
	require.Equal(t, saved.Revision, rules[1].Revision)
	q.Group = &pointGroup{Kind: "threshold", Field: "value", Unit: "bar"}
	q.State = nil
	low, high := 10.0, 20.0
	q.Low, q.High = &low, &high
	_, rules, err = run()
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.Equal(t, "a", rules[0].Binding.RecordID)
	q.Hysteresis = 6
	_, _, err = run()
	require.ErrorIs(t, err, ErrInvalid)
}
