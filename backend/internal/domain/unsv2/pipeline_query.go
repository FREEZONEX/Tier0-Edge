package unsv2

import (
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"strings"
	"time"
)

type DataQueries struct {
	Queries []DataQuery `json:"queries"`
}
type DataQuery struct {
	total                    *RecordTotalOption
	projection               string
	findProjection           []string
	checkUnprojectedEnvelope bool
	rawAggregateResult       bool
	sampleScope              *sampleQueryScope
	sampleSeries             bool
	QueryID                  string                       `json:"queryId"`
	CollectionID             string                       `json:"collectionId"`
	RecordID                 string                       `json:"recordId,omitempty"`
	Pipeline                 []map[string]json.RawMessage `json:"pipeline"`
	ResultMode               string                       `json:"resultMode,omitempty"`
	Page                     *PipelinePage                `json:"page,omitempty"`
}
type sampleQueryScope struct {
	RecordIDs []string
	From      int64
	To        int64
	// Series pagination narrows the SQL read while type checking uses every requested Record.
	pageRecordIDs []string
}

func (q DataQuery) validateScope(kind string) error {
	if q.sampleScope != nil && kind == "samples" {
		return nil
	}
	return validatePipelineRecordScope(kind, q.RecordID, "recordId")
}

type PipelinePage struct {
	Size   int    `json:"size,omitempty"`
	Mode   string `json:"mode,omitempty"`
	Page   int    `json:"page,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// Sample scope is part of query identity, independent of document predicates.
// It cannot be broadened by $or or by replacing/projecting the recordId field.
func validatePipelineRecordScope(kind, recordID, path string) error {
	if kind == "samples" && !unsmeta.ValidID(recordID) {
		return invalid(path, "samples queries require one valid recordId outside the pipeline")
	}
	if kind == "records" && recordID != "" {
		return invalid(path, "recordId is only accepted by samples queries")
	}
	return nil
}

func pipelinePagination(kind string, q DataQuery) (int, int, error) {
	mode := q.ResultMode
	if mode == "" {
		mode = "all"
	}
	if mode != "all" && mode != "first" {
		return 0, 0, invalid("resultMode", "resultMode must be all or first")
	}
	if q.Page != nil && len(q.Pipeline) > 0 {
		last := q.Pipeline[len(q.Pipeline)-1]
		_, count := last["$count"]
		_, exists := last["$exists"]
		if len(last) == 1 && (count || exists) {
			return 0, 0, invalid("page", "a pipeline ending in $count or $exists returns one row and does not accept page")
		}
	}
	if mode == "first" {
		if q.Page != nil {
			return 0, 0, invalid("page", "first does not accept page")
		}
		return 1, 0, nil
	}
	if q.Page == nil {
		return 20, 0, nil
	}
	p := *q.Page
	if p.Size == 0 {
		p.Size = 20
	}
	if p.Size < 1 || p.Size > 200 || p.Page < 0 || p.Page > 1000000 {
		return 0, 0, invalid("page", "size must be 1 to 200 and page a nonnegative integer")
	}
	if p.Mode != "" && p.Mode != "offset" && p.Mode != "cursor" {
		return 0, 0, invalid("page.mode", "mode must be offset or cursor")
	}
	if p.Mode == "cursor" && p.Page != 0 || p.Mode == "offset" && p.Cursor != "" || p.Cursor != "" && p.Page != 0 {
		return 0, 0, invalid("page", "cursor and offset page cannot be combined")
	}
	offset := 0
	if p.Page > 0 {
		offset = (p.Page - 1) * p.Size
	}
	if len(p.Cursor) > pipelineCursorMaxBytes {
		return 0, 0, invalid("page.cursor", "invalid cursor")
	}
	if offset < 0 || offset > 1000000 {
		return 0, 0, invalid("page", "offset exceeds 1000000")
	}
	return p.Size, offset, nil
}
func (s *Service) DataQuery(ctx context.Context, kind string, request DataQueries) (any, error) {
	if kind != "records" && kind != "samples" {
		return nil, invalid("operation", "expected records or samples")
	}
	if err := require(ctx, "uns.read"); err != nil {
		return nil, err
	}
	if len(request.Queries) < 1 || len(request.Queries) > MaxQueries {
		return nil, invalid("queries", "1 to 20 queries required")
	}
	seen := map[string]bool{}
	budget := 0
	for i, q := range request.Queries {
		if err := q.validateScope(kind); err != nil {
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
		if q.Pipeline == nil {
			return nil, pipelineQueryFault(i, q.QueryID, invalid("pipeline", "pipeline must be an array; use [] to list all records"))
		}
		if q.QueryID == "" || len(q.QueryID) > 128 || seen[q.QueryID] {
			return nil, pipelineQueryFault(i, q.QueryID, invalid("queryId", "unique nonempty queryId up to 128 characters required"))
		}
		seen[q.QueryID] = true
		size, _, err := pipelinePagination(kind, q)
		if err != nil {
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
		budget += size
		if len(q.Pipeline) > 32 {
			return nil, pipelineQueryFault(i, q.QueryID, pipelineError("at most 32 stages"))
		}
	}
	if budget > 2000 {
		return nil, invalid("queries", "requested result row budget exceeds 2000")
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ctx = repo.WithUnsTransaction(bounded, repo.GetUnsConn(ctx).WithContext(bounded))
	release, err := s.admitDataWork(ctx)
	if err != nil {
		return nil, pipelineRuntimeError(err)
	}
	defer release()
	results := make([]map[string]any, 0, len(request.Queries))
	bytes := 0
	err = repo.GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL statement_timeout='15000ms'").Error; err != nil {
			return err
		}
		qctx := repo.WithUnsTransaction(ctx, tx)
		for i, q := range request.Queries {
			result, err := s.runDataQuery(qctx, tx, kind, i, q, &bytes)
			if err != nil {
				return err
			}
			results = append(results, result)
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, pipelineRuntimeError(err)
	}
	out := map[string]any{"results": results}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if len(encoded) > MaxQueryResponseBytes {
		return nil, problem("RESPONSE_TOO_LARGE", "query exceeds 8 MiB; reduce page size or projected fields")
	}
	return out, nil
}
func pipelineRuntimeError(err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &pg) && pg.Code == "57014" {
		return &Fault{Code: "QUERY_TIMEOUT", Message: "Query exceeded its 15 second execution budget", Retryable: true, Repair: "Narrow filters, simplify joins, or reduce batch size"}
	}
	if errors.As(err, &pg) {
		if budget := expressionRuntimeError(pg.Message); budget != nil {
			return budget
		}
		if budget := lookupRuntimeError(pg.Message); budget != nil {
			return budget
		}
		if pg.Code == "22003" || pg.Code == "22012" {
			return pipelineError("numeric expression exceeds supported range")
		}
		if pg.Code == "22P02" && strings.Contains(pg.Message, "lookup result exceeds") {
			return pipelineError("lookup result exceeds 200 rows; narrow or aggregate its pipeline")
		}
		switch pg.Code {
		case "22007", "22008", "22021", "22023", "22P02", "22P05", "42846":
			return pipelineError("expression value cannot be converted to the requested type or date; check the input value and expression arguments")
		}
	}
	return classify(err)
}
func (s *Service) ValidateDataQuery(ctx context.Context, kind string, request DataQueries) (any, error) {
	if kind != "records" && kind != "samples" {
		return nil, invalid("operation", "expected records or samples")
	}
	if len(request.Queries) < 1 || len(request.Queries) > MaxQueries {
		return nil, invalid("queries", "1 to 20 queries required")
	}
	seen := map[string]bool{}
	budget := 0
	for i, q := range request.Queries {
		if err := q.validateScope(kind); err != nil {
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
		if q.Pipeline == nil {
			return nil, pipelineQueryFault(i, q.QueryID, invalid("pipeline", "pipeline must be an array; use [] to list all records"))
		}
		if q.QueryID == "" || len(q.QueryID) > 128 || seen[q.QueryID] {
			return nil, invalid("queryId", "unique queryId required")
		}
		seen[q.QueryID] = true
		size, _, err := pipelinePagination(kind, q)
		budget += size
		if err != nil {
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
		c := &pipelineCompiler{ctx: ctx}
		p, err := c.source(kind, q.CollectionID, q.RecordID, q.sampleScope)
		if err == nil {
			var simple bool
			p, simple, err = c.simple(p, kind, q.Pipeline)
			if err == nil && !simple {
				p, err = c.compile(p, q.Pipeline, 0)
			}
		}
		if err == nil {
			var mode string
			mode, err = pipelinePageMode(q, p)
			if err == nil && mode == "cursor" && q.Page != nil && q.Page.Cursor != "" {
				var binding string
				binding, err = pipelineCursorBinding(ctx, kind, q, p)
				if err == nil {
					_, err = s.readPipelineCursor(q.Page.Cursor, binding, p.seek)
				}
			}
		}
		if err != nil {
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
	}
	if budget > 2000 {
		return nil, invalid("queries", "requested row budget exceeds 2000")
	}
	return map[string]any{"valid": true, "queryCount": len(request.Queries), "snapshotScope": "thisRequestOnly"}, nil
}

func (s *Service) runDataQuery(qctx context.Context, tx *gorm.DB, kind string, i int, q DataQuery, bytes *int) (out map[string]any, queryErr error) {
	started := time.Now()
	var capture *shapeCapture
	if kind == "records" && unsmeta.AutoIndexModeOf(qctx) != unsmeta.AutoIndexModeOff {
		capture = &shapeCapture{leading: true}
	}
	defer func() {
		if capture != nil && capture.schema != nil {
			if shape, ok := pipelineShape(kind, q, capture); ok {
				s.observeShape(qctx, q.CollectionID, shape, time.Since(started), queryResultRows(out), queryErr)
			}
		}
	}()
	size, offset, _ := pipelinePagination(kind, q)
	var seriesIDs []string
	var seriesTotal int
	if q.sampleSeries {
		// Slice the requested identities before reading Samples. Each page
		// aggregates only its Records and includes empty series for those IDs.
		scope := *q.sampleScope
		seriesTotal = len(scope.RecordIDs)
		seriesIDs = scope.RecordIDs[min(offset, seriesTotal):min(offset+size, seriesTotal)]
		scope.pageRecordIDs = seriesIDs
		q.sampleScope = &scope
	}
	p, err := compileDataQueryPage(qctx, kind, q, capture)
	if err != nil {
		return nil, pipelineQueryFault(i, q.QueryID, err)
	}
	if q.sampleSeries {
		result, err := sampleSeriesResult(tx, p, seriesIDs, size, offset, seriesTotal, bytes)
		if err != nil {
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
		return result, nil
	}
	pageMode, err := pipelinePageMode(q, p)
	if err != nil {
		return nil, pipelineQueryFault(i, q.QueryID, err)
	}
	var total any
	if q.total != nil {
		cap := q.total.Max
		if cap == 0 {
			cap = recordDefaultTotal
		}
		if cap < 1 || cap > recordMaximumTotal {
			return nil, invalid("count.max", "must be 1 to 100000")
		}
		if q.Page != nil && q.Page.Cursor != "" {
			return nil, invalid("count", "total cannot be combined with a continuation cursor")
		}
		var n int64
		args := append(append([]any{}, p.args...), cap+1)
		countSource := " FROM (" + p.sql + ") p"
		if p.direct {
			// A direct plan contains only filters and sorts. Count matching
			// rows without sorting or building JSON documents.
			countSource = p.from
		}
		if err := tx.Raw("SELECT count(*) FROM (SELECT 1"+countSource+" LIMIT ?) counted", args...).Scan(&n).Error; err != nil {
			return nil, pipelineRuntimeError(err)
		}
		total = map[string]any{"count": min(n, int64(cap)), "capped": n > int64(cap)}
	}
	statement, args, binding, err := s.dataQueryPageStatement(qctx, kind, q, p, pageMode, size, offset)
	if err != nil {
		return nil, pipelineQueryFault(i, q.QueryID, err)
	}
	projectedFind := projectedRecordFind(kind, q, pageMode)
	bytesBeforePage := *bytes
	rows, err := tx.Raw(statement, args...).Rows()
	if err != nil {
		return nil, pipelineQueryFault(i, q.QueryID, pipelineRuntimeError(err))
	}
	items := make([]any, 0, size)
	count := 0
	var lastSeek []byte
	for rows.Next() {
		var raw []byte
		var seekRaw []byte
		var rowBytes int
		switch {
		case projectedFind:
			err = rows.Scan(&raw, &seekRaw, &rowBytes)
		case pageMode == "cursor":
			err = rows.Scan(&raw, &seekRaw)
		default:
			err = rows.Scan(&raw)
		}
		if err != nil {
			rows.Close()
			return nil, pipelineQueryFault(i, q.QueryID, err)
		}
		count++
		if !projectedFind {
			rowBytes = len(raw)
		}
		*bytes += rowBytes
		if *bytes > MaxQueryResponseBytes {
			rows.Close()
			return nil, pipelineQueryFault(i, q.QueryID, problem("RESPONSE_TOO_LARGE", "query exceeds 8 MiB; reduce page size or projected fields"))
		}
		if count <= size {
			if pageMode == "cursor" {
				lastSeek = seekRaw
			}
			if kind == "records" && q.rawAggregateResult && len(raw) > 0 && raw[0] == '{' {
				items = append(items, json.RawMessage(raw))
				continue
			}
			var item any
			if err = decodeNumberJSON(raw, &item); err != nil {
				rows.Close()
				return nil, err
			}
			items = append(items, item)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, pipelineQueryFault(i, q.QueryID, pipelineRuntimeError(err))
	}
	// The legacy standalone read validates its encoded, unprojected envelope.
	// Go JSON escaping expands bytes by at most sixfold. Replay a wide page
	// inside the same snapshot when that conservative bound cannot prove its
	// original envelope fits, leaving room for cursor and page metadata.
	if projectedFind && q.checkUnprojectedEnvelope && *bytes-bytesBeforePage > MaxQueryResponseBytes/8 {
		*bytes = bytesBeforePage
		q.findProjection = nil
		capture = nil // The successful replay records the one query shape.
		return s.runDataQuery(qctx, tx, kind, i, q, bytes)
	}
	result := map[string]any{"queryId": q.QueryID}
	if total != nil {
		result["total"] = total
	}
	if q.ResultMode == "first" {
		result["resultMode"] = "first"
		result["item"] = nil
		if len(items) > 0 {
			result["item"] = items[0]
		}
	} else {
		result["resultMode"] = "all"
		result["items"] = items
		var next any
		var nextPage any
		hasMore := count > size
		if hasMore {
			if pageMode == "offset" && offset+size > 1000000 {
				return nil, pipelineQueryFault(i, q.QueryID, invalid("page", "query exceeds maximum pageable offset; narrow the filter"))
			}
			if pageMode == "cursor" {
				var lastValues []*string
				if err = json.Unmarshal(lastSeek, &lastValues); err != nil {
					return nil, err
				}
				next, err = s.nextPipelineCursor(binding, lastValues)
				if err != nil {
					return nil, pipelineQueryFault(i, q.QueryID, err)
				}
			} else {
				nextPage = pipelineOffsetNext(offset, size)
			}
		}
		result["pageInfo"] = map[string]any{"mode": pageMode, "hasMore": hasMore, "nextCursor": next, "nextPage": nextPage, "snapshotScope": "thisRequestOnly"}
	}
	return result, nil
}

func compileDataQueryPage(ctx context.Context, kind string, q DataQuery, capture *shapeCapture) (pipelinePlan, error) {
	c := &pipelineCompiler{ctx: ctx, capture: capture}
	p, err := c.source(kind, q.CollectionID, q.RecordID, q.sampleScope)
	if capture != nil {
		capture.schema = p.schema
	}
	if err != nil {
		return p, err
	}
	p, simple, err := c.simple(p, kind, q.Pipeline)
	if err != nil || simple {
		return p, err
	}
	stages := q.Pipeline
	if kind == "records" {
		p, stages, err = c.boundedRecordPrefix(p, stages)
		if err != nil {
			return p, err
		}
	}
	return c.compile(p, stages, 0)
}

func (s *Service) dataQueryPageStatement(ctx context.Context, kind string, q DataQuery, p pipelinePlan, mode string, size, offset int) (string, []any, string, error) {
	limit := size + 1
	if q.ResultMode == "first" {
		limit = 1
	}
	args := append([]any{}, p.args...)
	if mode != "cursor" {
		statement := "SELECT p.doc FROM (" + p.sql + ") p ORDER BY p.ord"
		if p.direct {
			statement = p.sql
		}
		return statement + " LIMIT ? OFFSET ?", append(args, limit, offset), "", nil
	}
	binding, err := pipelineCursorBinding(ctx, kind, q, p)
	if err != nil {
		return "", nil, "", err
	}
	from := p.from
	if q.Page != nil && q.Page.Cursor != "" {
		after, err := s.readPipelineCursor(q.Page.Cursor, binding, p.seek)
		if err != nil {
			return "", nil, "", err
		}
		if after != nil {
			seekSQL, seekArgs := pipelineSeekAfter(p.seek, after)
			from += " AND (" + seekSQL + ")"
			args = append(args, seekArgs...)
		}
	}
	if projectedRecordFind(kind, q, mode) {
		statement := projectedFindPage(recordPageKeys(p.seek), from, p.order)
		args = append([]any{q.findProjection}, args...)
		return statement, append(args, limit), binding, nil
	}
	statement := "SELECT " + DataDocumentSQL(kind, "b") + " AS doc," + pipelineSeekColumns(p.seek) + " AS seek" + from + p.order + " LIMIT ?"
	return statement, append(args, limit), binding, nil
}

func projectedRecordFind(kind string, q DataQuery, mode string) bool {
	return kind == "records" && mode == "cursor" && len(q.findProjection) > 0
}

func queryResultRows(out map[string]any) int64 {
	if items, ok := out["items"].([]any); ok {
		return int64(len(items))
	}
	if count, ok := out["count"].(int); ok {
		return int64(count)
	}
	if out["item"] != nil {
		return 1
	}
	return 0
}
