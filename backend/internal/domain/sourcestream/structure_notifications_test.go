package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

type structureFixture struct {
	ProtocolRuntime
	tags []StructureTag
	fail error
}

func (f *structureFixture) ScanStructure(context.Context, int64, RuntimeSource, Credential) ([]StructureTag, error) {
	return f.tags, f.fail
}

func TestStructureNotificationLifecycle(t *testing.T) {
	t.Chdir("../../..")
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	require.NoError(t, store.CommonDB().Exec("INSERT INTO sys_user_group(id,group_name) VALUES (5678,'Plant operators')").Error)
	require.NoError(t, store.CommonDB().Exec("INSERT INTO sys_user_group_member(group_id,user_id) VALUES(5678,1)").Error)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.stream", "uns.read", "uns.write")
	t.Setenv("LANGUAGE", "zh-CN")
	en := "en_US"
	_, err := repo.NewUserConfigRepo(store.CommonDB()).UpdateUserConfig(ctx, 1, nil, &en)
	require.NoError(t, err)
	programV2SourceFixture(t, store, 8101)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Temperatures", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	table := pair["collection"].(repo.UnsMeta)
	runtime := &structureFixture{tags: []StructureTag{{Key: "t", Name: "T", Type: "Float", Signature: "float", Matches: true}, {Key: "p", Name: "P", Type: "Float", Signature: "float", Matches: true}}}
	s := New(runtime, programV2RealExecutor{}, "")
	t.Cleanup(s.Close)
	s.SetAsyncReady(func() bool { return true })
	s.SetWatchState(func(WatchQuery) string { return "ready" })
	allowed := true
	s.SetProgramAuthorityResolver(func(ctx_ context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
		require.Equal(t, repo.ProgramAuthorityRef{Kind: "user", ID: 1}, ref)
		if !allowed {
			return contextx.Subject{}, ErrForbidden
		}
		sub, _ := contextx.SubjectFrom(ctx)
		return sub, nil
	})
	def := programV2Definition(fmt.Sprintf(`module.exports=api=>{
 const plc=api.sources.use({id:"8101",resources:["opcua:ns=2;s=temp"]});
 const out=api.uns.use({collectionId:%q,access:"write"});
 api.stream.onSource({id:"collect",source:plc,resourceRefs:["opcua:ns=2;s=temp"]},async ctx=>await out.write({recordId:"t",record:{},sample:{value:ctx.input.value}}));
 };`, table.ID))
	config, _ := json.Marshal(map[string]any{"sourceId": "8101", "entryId": "collect", "target": table.ID, "groupIds": []string{"5678"}, "userIds": []string{"1"}})
	def.Extensions = map[string]json.RawMessage{"structureNotifications": config}
	view, err := s.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	id := view["id"].(int64)
	_, err = s.Deploy(ctx, id, view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	plans, err := s.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	scan := func() { t.Helper(); require.NoError(t, s.scanStructureMapping(ctx, plans[0])) }
	messages := func() []repo.NotifyMessage {
		t.Helper()
		var msgs []repo.NotifyMessage
		require.NoError(t, store.CommonDB().Order("id").Find(&msgs).Error)
		return msgs
	}
	scan()
	require.Empty(t, messages())

	runtime.tags = []StructureTag{{Key: "t", Name: "Air", Type: "String", Signature: "str", Matches: true}, {Key: "h", Name: "Humidity", Type: "Float", Signature: "float", Matches: true}}
	scan()
	msgs := messages()
	require.Len(t, msgs, 1)
	require.Equal(t, "Data structure change · "+def.Name, msgs[0].Title)
	for _, label := range []string{"Temperatures", "Renamed T → Air", "Air type changed: Float → String", "Added Humidity"} {
		require.Contains(t, msgs[0].Content, label)
	}
	link, err := url.Parse(msgs[0].Link)
	require.NoError(t, err)
	require.Equal(t, "mapping", link.Query().Get("tab"))
	require.Equal(t, table.ID, link.Query().Get("collectionId"))
	runtime.fail = errors.New("offline")
	require.Error(t, s.scanStructureMapping(ctx, plans[0]))
	require.Len(t, messages(), 1)
	runtime.fail = nil
	zh := "zh_CN"
	_, err = repo.NewUserConfigRepo(store.CommonDB()).UpdateUserConfig(ctx, 1, nil, &zh)
	require.NoError(t, err)
	scan()
	scan()
	msgs = messages()
	require.Len(t, msgs, 2)
	require.Contains(t, msgs[1].Content, "删除 P")
	allowed = false
	runtime.tags[0].Name = "restricted"
	scan()
	require.Len(t, messages(), 2)
	var recipients []int64
	require.NoError(t, store.CommonDB().Model(&repo.UserMessage{}).Pluck("user_id", &recipients).Error)
	require.Equal(t, []int64{1, 1}, recipients)
}

func TestStructureMappingRoutes(t *testing.T) {
	m := structureMapping{Outputs: []string{"one", "two"}, Routes: map[string]int{"override": 1}, FolderRoutes: map[string]int{`[["uri","s=Line"]]`: 0}, Depth: 1, OmitRoot: [2]string{"std", "i=85"}}
	path := [][2]string{{"std", "i=85"}, {"uri", "s=Line"}}
	require.Equal(t, "one", m.target(StructureTag{Key: "new", Path: path}))
	require.Equal(t, "two", m.target(StructureTag{Key: "override", Path: path}))
	require.Empty(t, m.target(StructureTag{Key: "new", Path: [][2]string{{"uri", "s=Other"}}}))
	previous := map[string]mappedTag{"x": {Name: "Temperature", Type: "Float", Signature: "float", Target: "one"}}
	next := map[string]mappedTag{"x": {Name: "Temperature", Type: "String", Signature: "string"}}
	changes := compareStructure(previous, next)
	require.Len(t, changes, 1)
	require.Equal(t, "one", changes[0].target)
	require.Equal(t, structureChange{target: "one", kind: "typeChanged", name: "Temperature", before: "Float", after: "String"}, changes[0])
	require.Empty(t, next)
}

// Stored extensions were opaque before structure notifications. Loading old
// releases must keep working even when their optional configuration is invalid.
func TestStructureConfigOnlyGatesPublication(t *testing.T) {
	def := programV2Definition("module.exports = () => {}")
	def.Extensions = map[string]json.RawMessage{"structureNotifications": json.RawMessage(`{"legacy":true}`)}
	require.NoError(t, def.ValidateDraft())
	require.Error(t, def.ValidateDeployment(0, SourceDefinition{}))
}

func TestStructureNotificationsRespectStreamAccess(t *testing.T) {
	t.Chdir("../../..")
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	ctx := programV2ServiceContext("uns.stream.manage", "uns.source", "uns.stream", "uns.read", "uns.write")
	iam := repo.NewIAMRepo(ctx)
	opUser, err := iam.CreateUser(ctx, repo.UserCreate{UserName: "struct-operator", Password: "test-password", RoleID: repo.SystemRoleOperatorID, Status: 1})
	require.NoError(t, err)
	operatorID := opUser["userId"].(int64)
	programV2SourceFixture(t, store, 8102)
	pair, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{Name: "Pressures", RecordSchema: &unsmeta.Schema{Type: "object"}, SampleSchema: &unsmeta.Schema{Type: "object"}})
	require.NoError(t, err)
	table := pair["collection"].(repo.UnsMeta)
	runtime := &structureFixture{tags: []StructureTag{{Key: "p", Name: "P", Type: "Float", Signature: "float", Matches: true}}}
	s := New(runtime, programV2RealExecutor{}, "")
	t.Cleanup(s.Close)
	s.SetAsyncReady(func() bool { return true })
	s.SetWatchState(func(WatchQuery) string { return "ready" })
	s.SetProgramAuthorityResolver(func(_ context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
		return contextx.Subject{UserID: ref.ID, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream": {}, "uns.source": {}, "uns.read": {}}}, nil
	})
	def := programV2Definition(fmt.Sprintf(`module.exports=api=>{
 const plc=api.sources.use({id:"8102",resources:["opcua:ns=2;s=temp"]});
 const out=api.uns.use({collectionId:%q,access:"write"});
 api.stream.onSource({id:"collect",source:plc,resourceRefs:["opcua:ns=2;s=temp"]},async ctx=>await out.write({recordId:"p",record:{},sample:{value:ctx.input.value}}));
 };`, table.ID))
	config, _ := json.Marshal(map[string]any{"sourceId": "8102", "entryId": "collect", "target": table.ID, "userIds": []string{"1", fmt.Sprint(operatorID)}})
	def.Extensions = map[string]json.RawMessage{"structureNotifications": config}
	view, err := s.SaveStream(ctx, 0, 0, def)
	require.NoError(t, err)
	id := view["id"].(int64)
	_, err = s.Deploy(ctx, id, view["revision"].(int64), 0, 0)
	require.NoError(t, err)
	require.NoError(t, s.ActivateReadyProgramV2(ctx))
	_, err = repo.SaveStreamAccess(ctx, repo.FleetEngineerLocalNode, fmt.Sprint(id), 0, []repo.StreamPrincipal{{PrincipalType: "user", PrincipalID: "1"}})
	require.NoError(t, err)
	plans, err := s.Plans(ctx)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	require.NoError(t, s.scanStructureMapping(ctx, plans[0]))
	runtime.tags = []StructureTag{{Key: "p", Name: "Pressure", Type: "String", Signature: "str", Matches: true}}
	require.NoError(t, s.scanStructureMapping(ctx, plans[0]))
	var recipients []int64
	require.NoError(t, store.CommonDB().Model(&repo.UserMessage{}).Pluck("user_id", &recipients).Error)
	require.Equal(t, []int64{1}, recipients)

	// 同一轮的删除按每个有权接收的用户的语言投递。
	t.Setenv("LANGUAGE", "en-US")
	zh := "zh-CN"
	_, err = repo.NewUserConfigRepo(store.CommonDB()).UpdateUserConfig(ctx, operatorID, nil, &zh)
	require.NoError(t, err)
	_, err = repo.SaveStreamAccess(ctx, repo.FleetEngineerLocalNode, fmt.Sprint(id), 1, []repo.StreamPrincipal{
		{PrincipalType: "user", PrincipalID: "1"}, {PrincipalType: "user", PrincipalID: fmt.Sprint(operatorID)},
	})
	require.NoError(t, err)
	runtime.tags = nil
	require.NoError(t, s.scanStructureMapping(ctx, plans[0]))
	require.NoError(t, s.scanStructureMapping(ctx, plans[0]))
	var deliveries []struct {
		UserID         int64
		Title, Content string
	}
	require.NoError(t, store.CommonDB().Table("sys_user_message u").
		Select("u.user_id,m.title,m.content").Joins("JOIN sys_notify_message m ON m.id=u.message_id").
		Order("u.id").Find(&deliveries).Error)
	require.Len(t, deliveries, 3)
	for _, msg := range deliveries[1:] {
		if msg.UserID == operatorID {
			require.Equal(t, "数据结构变更 · "+def.Name, msg.Title)
			require.Contains(t, msg.Content, "删除 Pressure")
		} else {
			require.Equal(t, int64(1), msg.UserID)
			require.Equal(t, "Data structure change · "+def.Name, msg.Title)
			require.Contains(t, msg.Content, "Deleted Pressure")
		}
	}
	require.NotEqual(t, deliveries[1].UserID, deliveries[2].UserID)
}
