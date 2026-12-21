package unsmeta

import (
	"context"
	"encoding/json"
	"time"

	repo "backend/internal/repo"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
)

// $lookup 缺索引时的去向
const (
	// LookupIndexNone 索引不会来（不是 auto 模式、规格被禁用或在冷却、配额已超、集合不到 1 万条、
	// 24 小时内同一规格的请求已被跳过）：调用方不等索引，在读超时内直接执行
	LookupIndexNone = "none"
	// LookupIndexBuilding 已有以该字段开头的索引任务在排队或构建
	LookupIndexBuilding = "building"
	// LookupIndexQueued 已登记请求（本次新登记或已有未处理的），顾问不受施工窗口限制尽快建
	LookupIndexQueued = "queued"
)

// lookupRequestWaitLimit 一条 $lookup 请求最多等这么久没被顾问处理（顾问不受施工窗口限制，正常一两分钟内处理）；
// 超过就当索引不会来，直接执行，免得顾问出错时大集合关联一直 INDEX_PREPARING
const lookupRequestWaitLimit = 10 * time.Minute

// lookupTransientSkipBackoff 同规格的请求因为暂时性原因（长事务、配额正好满、同规格旧任务还在删、本轮没处理到等）被跳过后，
// 这段时间内当索引不会来、不再登记，直接执行。否则原因一直在（比如连接泄漏卡在 idle in transaction）时，
// 「登记 → 跳过 → 立刻重新登记」会让大集合关联一直 INDEX_PREPARING。最坏情况：503 约 1 分钟，直接执行 10 分钟，再试一次。
const lookupTransientSkipBackoff = 10 * time.Minute

// LookupIndexOutlook 判断 Record 集合 field 上缺的 $lookup 索引会不会来，会来但没登记时登记一个请求。
// rows 是调用方数到的有效记录数（可以截断，但要能分辨 1 万条）。ctx 要能写租户库（不能是只读事务）。
func LookupIndexOutlook(ctx context.Context, collectionID, field string, rows int64) (string, error) {
	db := repo.GetUnsConn(ctx).WithContext(ctx).Session(&gorm.Session{NewDB: true})
	building, err := leadingTaskInFlight(db, collectionID, field)
	if err != nil || building {
		if building {
			return LookupIndexBuilding, nil
		}
		return LookupIndexNone, err
	}
	if AutoIndexModeOf(ctx) != AutoIndexModeAuto || rows < createMinRows {
		return LookupIndexNone, nil
	}
	ready, err := autoIndexTablesReady(db)
	if err != nil || !ready {
		return LookupIndexNone, err
	}
	fields := []QueryIndexField{{Field: field, Direction: "asc", Form: IndexFormJSON}}
	key := AutoIndexSpecKey(fields)
	blocks, err := loadSpecBlocks(db, []string{collectionID})
	if err != nil {
		return LookupIndexNone, err
	}
	if _, blocked := blocks[collectionID][key]; blocked {
		return LookupIndexNone, nil
	}
	// 同规格已有未处理的请求：在等待上限内就是 queued，不再数配额、不再登记；超过上限说明顾问没在处理，按不会来
	var oldest *int64
	if err := db.Raw("SELECT min(created_at) FROM public.uns_index_advice WHERE collection_id=? AND spec_key=? AND kind='create' AND status='proposed' AND detail->>'request'='1'",
		collectionID, key).Scan(&oldest).Error; err != nil {
		return LookupIndexNone, err
	}
	if oldest != nil {
		waited := autoIndexNow().Sub(time.UnixMilli(*oldest))
		if waited < lookupRequestWaitLimit {
			return LookupIndexQueued, nil
		}
		logx.WithContext(ctx).Errorf("UNS lookup index request %s %s waited %s without being handled by the index advisor", collectionID, key, waited.Round(time.Second))
		return LookupIndexNone, nil
	}
	// 同规格的请求被跳过：规格本身不行（验证没过、集合太小、太大、规格无效）挡 24 小时；
	// 其余暂时性原因挡 lookupTransientSkipBackoff（作废的和已由别的检查处理的原因不挡）
	now := autoIndexNow()
	var skipped bool
	if err := db.Raw(`SELECT EXISTS(SELECT 1 FROM public.uns_index_advice WHERE collection_id=? AND spec_key=? AND kind='create' AND status='skipped' AND detail->>'request'='1'
 AND ((detail->>'skipReason' IN ? AND updated_at>?) OR (COALESCE(detail->>'skipReason','') NOT IN ? AND updated_at>?)))`,
		collectionID, key, specRejectedSkipReasons, now.Add(-skippedCooldown).UnixMilli(), unbackedSkipReasons, now.Add(-lookupTransientSkipBackoff).UnixMilli()).Scan(&skipped).Error; err != nil || skipped {
		return LookupIndexNone, err
	}
	app, auto, err := countPhysicalIndexes(db)
	if err != nil || app+auto > WorkspaceIndexLimit {
		return LookupIndexNone, err
	}
	if err := RequestAutoIndex(ctx, collectionID, fields, "lookup"); err != nil {
		return LookupIndexNone, err
	}
	return LookupIndexQueued, nil
}

// leadingTaskInFlight 是否有以 field 开头、能给等值关联用的 Record 索引任务在排队或构建
func leadingTaskInFlight(db *gorm.DB, collectionID, field string) (bool, error) {
	var rows []repo.UnsMeta
	if err := db.Where("kind='index_state' AND data->>'type'='queryIndexTask' AND data->>'collectionId'=? AND data->>'status' IN ('pending','building')", collectionID).Find(&rows).Error; err != nil {
		return false, err
	}
	for _, row := range rows {
		var task queryIndexTask
		if err := json.Unmarshal(row.Data, &task); err != nil {
			return false, err
		}
		index := task.Index
		if index.Kind != "records" || index.Type != "btree" || len(index.Fields) == 0 || index.Fields[0].Form == IndexFormScalar {
			continue
		}
		if first, err := ParseFieldPath(index.Fields[0].Field); err == nil && FormatFieldPath(first) == field {
			return true, nil
		}
	}
	return false, nil
}
