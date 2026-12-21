package unsv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"backend/internal/repo"
	"gorm.io/gorm"
)

// 评估只读取有界匹配结果并返回数据库实际计划，不执行任何写入。
func (s *Service) recordExplain(ctx context.Context, r novaRecordRequest) (any, error) {
	if r.Op == "aggregate" {
		return s.recordAggregateExplain(ctx, r)
	}
	if r.Op == "" {
		r.Op = "find"
	}
	if !contains([]string{"find", "updateMany", "deleteMany"}, r.Op) {
		return nil, invalid("op", "expected find, updateMany, deleteMany or aggregate")
	}
	if err := authorizeCollection(ctx, "read", r.CollectionID); err != nil {
		return nil, err
	}
	if r.Op != "find" {
		op := "write"
		if r.Op == "deleteMany" {
			op = "delete"
		}
		if err := authorizeCollection(ctx, op, r.CollectionID); err != nil {
			return nil, err
		}
	}
	limit := r.Limit
	if limit == 0 {
		limit = 1000
	}
	if limit < 1 || limit > 10000 {
		return nil, invalid("limit", "limit must be 1 to 10000")
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result := map[string]any{}
	err := repo.GetUnsConn(ctx).WithContext(bounded).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout='15000ms'").Error; err != nil {
			return err
		}
		qctx := repo.WithUnsTransaction(bounded, tx)
		predicate, args, err := CompileDataFilter(qctx, "records", r.CollectionID, "base:r", r.Filter)
		if err != nil {
			return err
		}
		order, err := CompileDataSort(qctx, "records", r.CollectionID, "base:r", r.Sort)
		if err != nil {
			return err
		}
		query := tx.Table("public.uns_record AS r").Where("r.collection_id=? AND r.deleted_at IS NULL", r.CollectionID).Where(predicate, args...).Select("r.id")
		if order != "" {
			query = query.Order(order)
		}
		query = query.Order("r.id").Limit(limit + 1)
		var ids []string
		if err := query.Pluck("r.id", &ids).Error; err != nil {
			return err
		}
		statement := query.Session(&gorm.Session{DryRun: true}).Find(&[]repo.UnsRecord{}).Statement
		var planRaw []byte
		if err := tx.Raw("EXPLAIN (FORMAT JSON) "+statement.SQL.String(), statement.Vars...).Row().Scan(&planRaw); err != nil {
			return err
		}
		var plans []map[string]any
		if err := json.Unmarshal(planRaw, &plans); err != nil {
			return err
		}
		plan := map[string]any{}
		if len(plans) > 0 {
			plan = plans[0]
		}
		capped := len(ids) > limit
		if capped {
			ids = ids[:limit]
		}
		if ids == nil {
			ids = []string{}
		}
		matched := len(ids)
		if len(ids) > 100 {
			ids = ids[:100]
		}
		result = map[string]any{"op": r.Op, "matchedCount": matched, "capped": capped, "sampleIds": ids, "plan": plan, "writesCommitted": false, "executionGuaranteed": false}
		return nil
	})
	return result, classify(err)
}

// 只规划与实际聚合相同的分页语句，不读取结果或执行 ANALYZE。
func (s *Service) recordAggregateExplain(ctx context.Context, r novaRecordRequest) (any, error) {
	if r.Count != nil || len(r.Sort) > 0 || len(r.Projection) > 0 || len(r.Filter) != 0 && string(r.Filter) != "{}" {
		return nil, invalid("pipeline", "aggregate explain accepts pipeline and pagination only")
	}
	query, _, err := recordReadQuery(ctx, "aggregate", r)
	if err != nil {
		return nil, err
	}
	if len(query.Pipeline) > 32 {
		return nil, pipelineError("at most 32 stages")
	}
	size, offset, err := pipelinePagination("records", query)
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := s.admitDataWork(bounded)
	if err != nil {
		return nil, pipelineRuntimeError(err)
	}
	defer release()
	var plan map[string]any
	err = repo.GetUnsConn(bounded).WithContext(bounded).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout='15000ms'").Error; err != nil {
			return err
		}
		qctx := repo.WithUnsTransaction(bounded, tx)
		compiled, err := compileDataQueryPage(qctx, "records", query, nil)
		if err != nil {
			return err
		}
		mode, err := pipelinePageMode(query, compiled)
		if err != nil {
			return err
		}
		statement, args, _, err := s.dataQueryPageStatement(qctx, "records", query, compiled, mode, size, offset)
		if err != nil {
			return err
		}
		var raw []byte
		if err = tx.Raw("EXPLAIN (FORMAT JSON) "+statement, args...).Row().Scan(&raw); err != nil {
			return err
		}
		if len(raw) > MaxQueryResponseBytes {
			return problem("RESPONSE_TOO_LARGE", "query plan exceeds 8 MiB; simplify the pipeline")
		}
		var plans []map[string]any
		if err = json.Unmarshal(raw, &plans); err != nil {
			return err
		}
		if len(plans) > 0 {
			plan = plans[0]
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, pipelineRuntimeError(err)
	}
	return map[string]any{"op": "aggregate", "plan": plan, "writesCommitted": false, "executionGuaranteed": false}, nil
}
