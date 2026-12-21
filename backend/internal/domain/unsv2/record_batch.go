package unsv2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	"gorm.io/gorm"
)

// readTx keeps all batch results on one local snapshot and one execution budget.
func (s *Service) readTx(ctx context.Context, fn func(context.Context, *gorm.DB) error) error {
	return s.runReadTx(ctx, false, fn)
}

func (s *Service) runReadTx(ctx context.Context, reuseDefinitions bool, fn func(context.Context, *gorm.DB) error) error {
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ctx = repo.WithUnsTransaction(bounded, repo.GetUnsConn(ctx).WithContext(bounded))
	release, err := s.admitDataWork(ctx)
	if err != nil {
		return err
	}
	defer release()
	db := repo.GetUnsConn(ctx).WithContext(ctx)
	_, nested := db.Statement.ConnPool.(gorm.TxCommitter)
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout='15000ms'").Error; err != nil {
			return err
		}
		txCtx := repo.WithUnsTransaction(ctx, tx)
		if reuseDefinitions && !nested {
			txCtx = unsmeta.WithCollectionReadSnapshot(txCtx, tx)
			txCtx = withBatchAppReadSnapshot(txCtx, tx)
		}
		return fn(txCtx, tx)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

// batchQueryOps 是 queryBatch 可用的单项读操作
var batchQueryOps = []string{"find", "count", "distinct", "aggregate", "get"}

var batchQueryID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

type recordBatchQuery struct {
	novaRecordRequest
	ID string `json:"id"`
}

type recordBatchRequest struct {
	Queries []json.RawMessage `json:"queries"`
	Scope   json.RawMessage   `json:"scope,omitempty"`
}

type recordBatchRunner func(context.Context, *gorm.DB) (any, error)

// recordQueryBatch executes on one repeatable-read snapshot. Each query gets a
// savepoint and its own response budget. The transaction shares one deadline.
func (s *Service) recordQueryBatch(ctx context.Context, raw []byte) (any, error) {
	var request recordBatchRequest
	if err := Decode(raw, &request); err != nil {
		return nil, err
	}
	if len(request.Queries) == 0 {
		return nil, invalid("queries", "at least one query required")
	}
	scope, err := parseRecordBatchScope(ctx, request)
	if err != nil {
		return nil, err
	}
	results := map[string]any{}
	type planned struct {
		id    string
		run   recordBatchRunner
		bind  func(context.Context, []string) (recordBatchRunner, error)
		index int
	}
	plans := []planned{}
	seen := make(map[string]bool, len(request.Queries))
	for i, rawQuery := range request.Queries {
		var q recordBatchQuery
		var head struct {
			ID string `json:"id"`
			Op string `json:"op"`
		}
		if json.Unmarshal(rawQuery, &head) != nil {
			return nil, invalid(fmt.Sprintf("queries[%d]", i), "JSON object required")
		}
		if !batchQueryID.MatchString(head.ID) || seen[head.ID] {
			return nil, invalid(fmt.Sprintf("queries[%d].id", i), "unique id matching ^[A-Za-z0-9_.-]{1,64}$ required")
		}
		seen[head.ID] = true
		if scope != nil && !scope.validQueryPosition(i, head.ID, head.Op) {
			return nil, invalid(fmt.Sprintf("queries[%d]", i), "scope requires two named find probes followed by aggregate queries")
		}
		fail := func(err error) {
			var fault *Fault
			if !errors.As(err, &fault) {
				fault = problem("INTERNAL_ERROR", "query failed").(*Fault)
			}
			copy := *fault
			// 开事务前的校验、编译与授权错误：该项没有执行（读操作的 execution 只会是 notStarted / rolledBack）
			copy.QueryID, copy.RolledBack = head.ID, true
			results[head.ID] = map[string]any{"ok": false, "error": &copy}
		}
		if err := validateBatchQuery(head.Op, rawQuery); err != nil {
			fail(err)
			continue
		}
		if err := Decode(rawQuery, &q); err != nil {
			fail(err)
			continue
		}
		if scope != nil {
			if i < batchScopeProbeCount {
				if err := scope.validateProbe(i, q); err != nil {
					return nil, err
				}
			} else {
				binding, err := prepareRecordBatchIDs(q.Pipeline)
				if err != nil {
					fail(err)
					continue
				}
				if err := authorizeBatchCollectionRead(ctx, q.CollectionID); err != nil {
					fail(err)
					continue
				}
				plans = append(plans, planned{id: head.ID, index: i, bind: func(qctx context.Context, ids []string) (recordBatchRunner, error) {
					pipeline, err := binding.bind(ids)
					if err != nil {
						return nil, err
					}
					bound := q
					bound.Pipeline = pipeline
					return s.batchQueryRunner(qctx, bound, i)
				}})
				continue
			}
		}
		run, err := s.batchQueryRunner(ctx, q, i)
		if err != nil {
			fail(err)
			continue
		}
		plans = append(plans, planned{id: head.ID, run: run, index: i})
	}
	if len(plans) > 0 {
		err := s.runReadTx(ctx, true, func(qctx context.Context, tx *gorm.DB) error {
			var scopeIDs []string
			var gate *Fault
			for _, plan := range plans {
				if plan.bind != nil {
					if scopeIDs == nil && gate == nil {
						scopeIDs, gate = scope.resolve(results)
					}
					if gate != nil {
						fault := *gate
						fault.QueryID = plan.id
						results[plan.id] = map[string]any{"ok": false, "error": &fault}
						continue
					}
				}
				savepoint := fmt.Sprintf("batch_query_%d", plan.index)
				if err := tx.SavePoint(savepoint).Error; err != nil {
					return err
				}
				run := plan.run
				var data any
				var err error
				if plan.bind != nil {
					run, err = plan.bind(qctx, scopeIDs)
				}
				if err == nil {
					data, err = run(qctx, tx)
				}
				if err != nil {
					if batchFatal(err) {
						return err
					}
					if rollback := tx.RollbackTo(savepoint).Error; rollback != nil {
						return rollback
					}
					var fault *Fault
					if !errors.As(pipelineRuntimeError(err), &fault) {
						return err
					}
					copy := *fault
					copy.QueryID, copy.RolledBack = plan.id, true
					results[plan.id] = map[string]any{"ok": false, "error": &copy}
					continue
				}
				results[plan.id] = map[string]any{"ok": true, "data": data}
			}
			return nil
		})
		if err != nil {
			return nil, pipelineRuntimeError(err)
		}
	}
	return map[string]any{"results": results}, nil
}

// batchFatal makes a statement timeout or an oversized child fail the batch.
func batchFatal(err error) bool {
	var fault *Fault
	if errors.As(pipelineRuntimeError(err), &fault) {
		return fault.Code == "QUERY_TIMEOUT" || fault.Code == "RESPONSE_TOO_LARGE"
	}
	return false
}

func authorizeBatchCollectionRead(ctx context.Context, collectionID string) error {
	if err := repo.RequireLocalCollectionRead(ctx, collectionID); err != nil {
		return classify(err)
	}
	return authorizeCollection(ctx, "read", collectionID)
}

// batchQueryRunner validates the child and prepares execution in the read transaction.
func (s *Service) batchQueryRunner(ctx context.Context, q recordBatchQuery, index int) (recordBatchRunner, error) {
	r := q.novaRecordRequest
	if err := authorizeBatchCollectionRead(ctx, r.CollectionID); err != nil {
		return nil, err
	}
	if len(r.Filter) == 0 {
		r.Filter = json.RawMessage(`{}`)
	}
	switch r.Op {
	case "get":
		if err := validateRecordGetIDs(r.IDs); err != nil {
			return nil, err
		}
		projection, err := recordWriteProjection(ctx, r)
		if err != nil {
			return nil, err
		}
		return func(qctx context.Context, tx *gorm.DB) (any, error) {
			return recordGetIn(qctx, tx, r.CollectionID, r.IDs, projection)
		}, nil
	case "find", "count", "distinct", "aggregate":
		query, shape, err := recordReadQuery(ctx, r.Op, r)
		if err != nil {
			return nil, err
		}
		query.QueryID = q.ID
		if _, _, err := pipelinePagination("records", query); err != nil {
			return nil, err
		}
		return func(qctx context.Context, tx *gorm.DB) (any, error) {
			bytes := 0
			result, err := s.runDataQuery(qctx, tx, "records", index, query, &bytes)
			if err != nil {
				return nil, err
			}
			data := shape(result)
			encoded, err := json.Marshal(data)
			if err != nil {
				return nil, err
			}
			if len(encoded) > MaxQueryResponseBytes {
				return nil, problem("RESPONSE_TOO_LARGE", "query result exceeds 8 MiB; reduce page size or projected fields")
			}
			return data, nil
		}, nil
	}
	return nil, invalid("op", "op must be find, count, distinct, aggregate or get")
}

// validateBatchQuery 使用 queryBatch 的逐项模型校验，不依赖是否存在同名独立路由。
// distinct 仍属于批量查询能力，其单独公共入口退役不改变批内契约。
func validateBatchQuery(op string, raw []byte) error {
	if !contains(batchQueryOps, op) {
		return invalid("op", "op must be find, count, distinct, aggregate or get")
	}
	operation, found := FindResourceOperation("recordQueryBatch")
	if !found {
		return problem("INTERNAL_ERROR", "query batch contract is unavailable")
	}
	request, err := json.Marshal(recordBatchRequest{Queries: []json.RawMessage{raw}})
	if err != nil {
		return err
	}
	_, err = validateResourceRequest(operation, request)
	return err
}
