package lineage

// 测试目标：UNSPlanner 只按当前部署的定义生成血缘，并与运行时判定一致。
// 正常路径：已部署的 program Stream（Source 输入、集合读写、Topic 引用）、App 授权、目录与 Topic 别名。
// 异常路径：已删除/停用的 App、回收站中的集合、Source 配置变更后需重新部署的 Stream 不进入血缘。

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"backend/internal/openlineage"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func meta(kind, id string, data any, deletedAt int64) repo.UnsMeta {
	raw, _ := json.Marshal(data)
	now := time.Now().UnixMilli()
	return repo.UnsMeta{ID: id, Kind: kind, Data: raw, Revision: 1, CreatedAt: now, UpdatedAt: now, DeletedAt: deletedAt}
}

func jobsByName(jobs []openlineage.JobSpec) map[string]openlineage.JobSpec {
	out := map[string]openlineage.JobSpec{}
	for _, job := range jobs {
		out[job.Name] = job
	}
	return out
}

func datasetNames(datasets []openlineage.DatasetSpec) []string {
	out := []string{}
	for _, dataset := range datasets {
		out = append(out, dataset.Namespace+" "+dataset.Name)
	}
	return out
}

func TestUNSPlanner_FollowsDeployedDefinitions(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	schema := map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "number", "unit": "°C"}}}
	rows := []repo.UnsMeta{
		meta("directory", "d-plant", map[string]any{"schemaVersion": 1, "name": "工厂"}, 0),
		meta("collection", "c-temp", map[string]any{"schemaVersion": 1, "name": "温度", "parentId": "d-plant", "recordSchema": schema, "sampleSchema": schema}, 0),
		meta("collection", "c-orders", map[string]any{"schemaVersion": 1, "name": "工单", "recordSchema": schema}, 0),
		meta("collection", "c-archived", map[string]any{"schemaVersion": 1, "name": "旧", "recordSchema": schema}, time.Now().UnixMilli()),
		meta("topic", "t-board", map[string]any{"schemaVersion": 1, "name": "看板", "parentId": "d-plant", "viewMode": "records", "collectionId": "c-temp"}, 0),
		meta("app", "app-live", map[string]any{"schemaVersion": 1, "name": "看板 App", "status": "active", "collections": []any{
			map[string]any{"alias": "temp", "collectionId": "c-temp", "permissions": []string{"record:read", "sample:read"}},
			map[string]any{"alias": "orders", "collectionId": "c-orders", "permissions": []string{"record:write"}},
			map[string]any{"alias": "old", "collectionId": "c-archived", "permissions": []string{"record:read"}}}}, 0),
		meta("app", "app-disabled", map[string]any{"schemaVersion": 1, "name": "停用", "status": "disabled", "collections": []any{
			map[string]any{"alias": "temp", "collectionId": "c-temp", "permissions": []string{"record:read"}}}}, 0),
		meta("app", "app-trashed", map[string]any{"schemaVersion": 1, "name": "回收站", "collections": []any{
			map[string]any{"alias": "temp", "collectionId": "c-temp", "permissions": []string{"record:read"}}}}, time.Now().UnixMilli()),
	}
	require.NoError(t, store.UnsDB().Create(&rows).Error)

	sources := repo.NewSourceStreamRepo(store)
	source, err := sources.CreateSource(ctx, repo.Source{Name: "车间 MQTT", Protocol: "mqtt", Document: `{"name":"车间 MQTT","protocol":"mqtt","role":"client","endpoint":"mqtt://Broker.local:1883","runtimeLocation":"local"}`})
	require.NoError(t, err)
	catalog := `[{"id":"mqtt:line/temp","name":"Temp","models":["publish","subscribe"],"metadata":{"topic":"line/temp","observed":false}}]`
	require.NoError(t, sources.ObserveSource(ctx, source.ID, source.Revision, "healthy", "", &catalog))
	source, err = sources.Source(ctx, source.ID)
	require.NoError(t, err)
	sourceID := strconv.FormatInt(source.ID, 10)
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{{ID: sourceID, Resources: []string{"mqtt:line/temp"}}},
		Topics: []streamexec.ProgramTopic{{CollectionID: "c-temp", Access: "write"}, {TopicID: "t-board", Space: "metadata", Access: "read"},
			{CollectionID: "c-orders", Access: "read"}},
		Entries: []streamexec.ProgramEntry{{ID: "request", Kind: "request"}},
	}
	bindings, err := repo.FreezeProgramV2Bindings(ctx, manifest)
	require.NoError(t, err)
	doc := `{"script":"lineage fixture"}`
	stream, err := sources.SaveProgramV2(ctx, repo.Stream{Name: "温度汇总", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)
	stream, version, err := sources.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest,
		[]repo.StreamSourceSnapshot{{Alias: sourceID, SourceID: source.ID, ConfigRevision: source.ConfigRevision, Resources: []string{"mqtt:line/temp"}}}, bindings)
	require.NoError(t, err)
	_, err = sources.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
	require.NoError(t, err)
	draft, err := sources.SaveProgramV2(ctx, repo.Stream{Name: "只有草稿", Model: "program", Document: doc}, 0, manifest)
	require.NoError(t, err)

	planner := NewUNSPlanner("Plant-A")
	jobs, err := planner.Plan(ctx, Settings{IncludeApps: true})
	require.NoError(t, err)
	all := jobsByName(jobs)
	require.Len(t, all, 2, "only the deployed Stream and the active App move data")
	streamJob := all["streams/"+strconv.FormatInt(stream.ID, 10)]
	require.NotContains(t, all, "streams/"+strconv.FormatInt(draft.ID, 10))
	require.Equal(t, []string{"mqtt://broker.local:1883 line/temp", "tier0://plant-a collections/c-orders", "tier0://plant-a collections/c-temp"},
		datasetNames(streamJob.Inputs), "the Topic read resolves to its collection")
	require.Equal(t, []string{"tier0://plant-a collections/c-temp"}, datasetNames(streamJob.Outputs))
	require.Equal(t, strconv.FormatInt(version.ID, 10), streamJob.Facets["stream"]["versionId"])
	temp := streamJob.Outputs[0]
	require.Equal(t, []openlineage.Identifier{
		{Namespace: "tier0://plant-a", Name: "namespace/工厂/温度", Type: "UNS_PATH"},
		{Namespace: "tier0://plant-a", Name: "namespace/工厂/看板", Type: "UNS_TOPIC"},
	}, temp.Symlinks)

	app := all["apps/app-live"]
	require.Equal(t, []string{"tier0://plant-a collections/c-temp"}, datasetNames(app.Inputs), "archived collections are left out")
	require.Equal(t, []string{"tier0://plant-a collections/c-orders"}, datasetNames(app.Outputs))

	jobs, err = planner.Plan(ctx, Settings{IncludeApps: false, DatasetNamespace: "tier0://factory"})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "tier0://factory", jobs[0].Outputs[0].Namespace)

	// A Source change the Stream was not redeployed for stops its execution.
	current, err := sources.Source(ctx, source.ID)
	require.NoError(t, err)
	_, err = sources.ChangeSource(ctx, source.ID, current.Revision, func(_ *gorm.DB, changed *repo.Source) error {
		changed.ConfigRevision++
		return nil
	})
	require.NoError(t, err)
	jobs, err = planner.Plan(ctx, Settings{IncludeApps: false})
	require.NoError(t, err)
	require.Empty(t, jobs, "lineage follows what the runtime executes")
}
