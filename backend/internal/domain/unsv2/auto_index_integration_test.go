package unsv2_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAutomaticIndexesBuildPinDisableAndAuthorization(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.manage": {}}})
	service := unsv2.New(unsmeta.New(), nil)
	defer service.Close()
	service.SetAutoIndex(unsv2.AutoIndexConfig{Mode: unsv2.AutoIndexModeAuto, Location: time.FixedZone("test-window", (2-time.Now().UTC().Hour())*3600)})
	t.Cleanup(func() { service.SetAutoIndex(unsv2.AutoIndexConfig{Mode: unsv2.AutoIndexModeAuto}) })
	schema := &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"status": {Type: "string"}, "amount": {Type: "number"}}}
	_, err := unsmeta.New().Save(ctx, "auto-orders", "collection", 0, unsmeta.Document{Name: "Auto Orders", SchemaVersion: 1, RecordSchema: schema})
	require.NoError(t, err)
	for start := 1; start <= 20001; start += 1000 {
		require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_record(collection_id,id,data,created_at,updated_at) SELECT 'auto-orders','r'||g,jsonb_build_object('status','s'||(g%50),'amount',g),1,1 FROM generate_series(?::integer,?::integer) g`, start, min(start+999, 20001)).Error)
	}
	shape := unsmeta.ShapeFromQuery("find", map[string]any{"status": "s1"}, nil, schema)
	encoded, _ := json.Marshal(shape)
	histogram := [unsmeta.ShapeHistogramSize]int64{}
	histogram[10] = 300
	require.NoError(t, unsmeta.FlushQueryShapeStats(ctx, []unsmeta.ShapeStatRow{{CollectionID: "auto-orders", ShapeHash: shape.Hash(), Bucket: unsmeta.HourBucket(time.Now()), Shape: encoded, Calls: 300, TotalMs: 90000, MaxMs: 2000, Histogram: histogram}}))
	require.NoError(t, unsmeta.RequestAutoIndexForShape(ctx, "auto-orders", shape.Hash()))
	changed, err := unsmeta.RunIndexAdvisor(ctx)
	require.NoError(t, err)
	require.True(t, changed)
	require.NoError(t, unsmeta.ReconcileQueryIndex(ctx))
	info, err := unsmeta.CollectionAutoIndexes(ctx, []string{"auto-orders"}, 20)
	require.NoError(t, err)
	require.Len(t, info["auto-orders"].AutoIndexes, 1)
	index := info["auto-orders"].AutoIndexes[0]
	require.Equal(t, "ready", index.State)
	var valid bool
	require.NoError(t, store.UnsDB().Raw("SELECT indisvalid AND indisready FROM pg_index WHERE indexrelid=to_regclass(?)", "public."+index.Name).Scan(&valid).Error)
	require.True(t, valid)
	invoke := func(ctx context.Context, op string, body any) error {
		raw, _ := json.Marshal(body)
		_, err := service.Execute(ctx, op, raw)
		return err
	}
	pin := map[string]any{"collectionId": "auto-orders", "indexId": index.ID, "action": "pin"}
	require.NoError(t, invoke(ctx, "autoIndexPin", pin))
	readonly := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 2, ResourceKeys: map[string]struct{}{"uns.read": {}}})
	require.Error(t, invoke(readonly, "autoIndexPin", pin))
	app := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, APIKeyAppID: "app", ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}}})
	require.Error(t, invoke(app, "autoIndexPin", pin))
	info, err = unsmeta.CollectionAutoIndexes(ctx, []string{"auto-orders"}, 20)
	require.NoError(t, err)
	require.Equal(t, 1, info["auto-orders"].AutoIndexes[0].Pinned)
	require.NoError(t, invoke(ctx, "autoIndexDisable", map[string]any{"collectionId": "auto-orders", "fields": index.Spec.Fields, "action": "disable"}))
	require.NoError(t, unsmeta.ReconcileQueryIndex(ctx))
	var exists bool
	require.NoError(t, store.UnsDB().Raw("SELECT to_regclass(?) IS NOT NULL", "public."+index.Name).Scan(&exists).Error)
	require.False(t, exists)
	info, err = unsmeta.CollectionAutoIndexes(ctx, []string{"auto-orders"}, 20)
	require.NoError(t, err)
	require.Len(t, info["auto-orders"].DisabledSpecs, 1)
	require.NoError(t, invoke(ctx, "autoIndexDisable", map[string]any{"collectionId": "auto-orders", "fields": index.Spec.Fields, "action": "enable"}))
	info, err = unsmeta.CollectionAutoIndexes(ctx, []string{"auto-orders"}, 20)
	require.NoError(t, err)
	require.Empty(t, info["auto-orders"].DisabledSpecs)
}

func TestAutomaticIndexCapturesCommittedWritesAndRedactedReads(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.manage": {}}})
	service := unsv2.New(unsmeta.New(), nil)
	defer service.Close()
	require.NoError(t, repo.ConfigureRecordChangeNotifier(store.UnsDB(), service.NotifyRecordChanges, service.ObserveRecordWrites))
	_, err := unsmeta.New().Save(ctx, "capture-orders", "collection", 0, unsmeta.Document{Name: "Capture Orders", SchemaVersion: 1, RecordSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"status": {Type: "string"}}}})
	require.NoError(t, err)
	_, err = service.Execute(ctx, "recordInsertOne", []byte(`{"collectionId":"capture-orders","data":{"status":"private-business-value"},"idempotencyKey":"capture-record"}`))
	require.NoError(t, err)
	_, err = service.Execute(ctx, "recordFind", []byte(`{"collectionId":"capture-orders","filter":{"status":"private-business-value"},"limit":1}`))
	require.NoError(t, err)
	service.Close()
	var rows []struct {
		ShapeHash string
		Shape     string
		Calls     int64
	}
	require.NoError(t, store.UnsDB().Raw("SELECT shape_hash,shape::text,calls FROM public.uns_query_shape_stat WHERE collection_id=?", "capture-orders").Scan(&rows).Error)
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.EqualValues(t, 1, row.Calls)
		require.NotContains(t, row.Shape, "private-business-value")
	}
}

// 采集写回循环只在 Service.Close 时停下。没有 Close 的 Service（测试里很常见）在自己的库关闭之后
// 才写回最后一批，这时包级连接可能为空（两个测试之间），也可能已换成下一个测试的库。
func recordQueryShape(t *testing.T, ctx context.Context, collection string) *unsv2.Service {
	t.Helper()
	service := unsv2.New(unsmeta.New(), nil)
	_, err := unsmeta.New().Save(ctx, collection, "collection", 0, unsmeta.Document{Name: collection, SchemaVersion: 1, RecordSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"status": {Type: "string"}}}})
	require.NoError(t, err)
	_, err = service.Execute(ctx, "recordFind", []byte(`{"collectionId":"`+collection+`","filter":{"status":"open"},"limit":1}`))
	require.NoError(t, err)
	return service
}

func TestQueryShapeFlushAfterStoreClosed(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.manage": {}}})
	service := recordQueryShape(t, ctx, "flush-closed")
	store.Close()
	require.Nil(t, repo.GetUnsConn(ctx))
	service.Close() // 写回到已关闭的库：报错并丢弃，不能让后台协程 panic
}

func TestQueryShapeFlushAfterStoreReplaced(t *testing.T) {
	nativeEdgeTestProduct(t)
	first, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.manage": {}}})
	service := recordQueryShape(t, ctx, "flush-replaced")
	first.Close()
	next, _ := testkit.NewTestDB(t)
	service.Close()
	var rows int64
	require.NoError(t, next.UnsDB().Raw("SELECT count(*) FROM public.uns_query_shape_stat").Scan(&rows).Error)
	require.Zero(t, rows, "statistics of a closed database must not land in the next one")
}

// Edge 读中心存储时，CollectionStorageRead 在调用方的事务里执行，不经 Execute 入口。
// 写回时这个事务早已提交，写回不能用它，否则这一分钟的统计整批丢失。
func TestQueryShapeFlushAfterRequestTransaction(t *testing.T) {
	nativeEdgeTestProduct(t)
	store, _ := testkit.NewTestDB(t)
	ctx := contextx.WithSubject(context.Background(), contextx.Subject{UserID: 1, ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.write": {}, "uns.manage": {}}})
	service := unsv2.New(unsmeta.New(), nil)
	defer service.Close()
	_, err := unsmeta.New().Save(ctx, "storage-orders", "collection", 0, unsmeta.Document{Name: "Storage Orders", SchemaVersion: 1, RecordSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"status": {Type: "string"}}}})
	require.NoError(t, err)
	require.NoError(t, store.UnsDB().Transaction(func(tx *gorm.DB) error {
		_, err := service.CollectionStorageRead(repo.WithUnsTransaction(ctx, tx), "storage-orders", "record.find", json.RawMessage(`{"filter":{"status":"open"},"limit":1}`))
		return err
	}))
	service.Close()
	var calls int64
	require.NoError(t, store.UnsDB().Raw("SELECT coalesce(sum(calls),0) FROM public.uns_query_shape_stat WHERE collection_id=?", "storage-orders").Scan(&calls).Error)
	require.EqualValues(t, 1, calls)
}
