package unsv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/zeromicro/go-zero/core/logx"
)

// 查询形状采集：每次 Record 查询结束时在进程内按 (租户, 集合, 形状, 小时) 累加，每分钟批量写回各租户库的
// uns_query_shape_stat。请求路径上只有一次形状提取、一次哈希和一次加锁累加，不访问数据库。
// 写回失败只记日志、丢掉这一分钟的数据（统计不需要精确）；QUERY_TIMEOUT 的形状随写回登记快速通道并唤醒顾问。

const (
	captureFlushInterval = time.Minute
	captureFlushTimeout  = 15 * time.Second
	// captureMaxKeys 进程内最多累积的 (集合, 形状, 小时) 数；超出的新形状丢弃到下次写回
	captureMaxKeys = 20000
)

type captureKey struct {
	tenant     string
	collection string
	hash       string
	bucket     int64
}

type captureTimeout struct {
	tenant     string
	collection string
	hash       string
}

// shapeCollector 是进程级的采集器（Service 内一个）
type shapeCollector struct {
	mu       sync.Mutex
	pending  map[captureKey]*unsmeta.ShapeStatRow
	timeouts map[captureTimeout]bool
	tenants  map[string]context.Context
	started  bool
	stop     chan struct{}
	done     sync.WaitGroup
	// flushHook 测试用：替换写回
	flushHook func(ctx context.Context, rows []unsmeta.ShapeStatRow) error
	// noWake 测试用：登记快速通道后不唤醒后台循环
	noWake bool
}

func (c *shapeCollector) add(ctx context.Context, tenant string, workspaceID int64, collectionID string, shape *unsmeta.QueryShape, hash string, elapsed time.Duration, rows int64, timeout bool) bool {
	now := time.Now()
	key := captureKey{tenant: tenant, collection: collectionID, hash: hash, bucket: unsmeta.HourBucket(now)}
	ms := float64(elapsed.Microseconds()) / 1000
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pending == nil {
		c.pending, c.timeouts, c.tenants = map[captureKey]*unsmeta.ShapeStatRow{}, map[captureTimeout]bool{}, map[string]context.Context{}
	}
	row := c.pending[key]
	if row == nil {
		if len(c.pending) >= captureMaxKeys {
			return c.started
		}
		row = &unsmeta.ShapeStatRow{CollectionID: collectionID, ShapeHash: hash, Bucket: key.bucket}
		if shape != nil {
			row.Shape, _ = json.Marshal(shape)
		}
		c.pending[key] = row
	}
	if _, ok := c.tenants[tenant]; !ok {
		// 写回用的后台 ctx，每分钟每租户算一次：连接池在这时绑定（测试夹具绑定的根连接照用），
		// 不带请求里的事务（写回时早已结束）、截止时间和其他值
		c.tenants[tenant] = repo.DetachUns(captureRoot(ctx))
	}
	row.Calls++
	if shape != nil {
		row.TotalMs += ms
		row.MaxMs = max(row.MaxMs, ms)
		row.Histogram[unsmeta.ShapeHistogramBucket(ms)]++
		row.Rows += rows
		if timeout {
			row.Timeouts++
			c.timeouts[captureTimeout{tenant: tenant, collection: collectionID, hash: hash}] = true
		}
	}
	return c.started
}

// take 取走当前累积的数据
func (c *shapeCollector) take() (map[string][]unsmeta.ShapeStatRow, map[string][]captureTimeout, map[string]context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rows := map[string][]unsmeta.ShapeStatRow{}
	for key, row := range c.pending {
		rows[key.tenant] = append(rows[key.tenant], *row)
	}
	timeouts := map[string][]captureTimeout{}
	for key := range c.timeouts {
		timeouts[key.tenant] = append(timeouts[key.tenant], key)
	}
	tenants := c.tenants
	c.pending, c.timeouts, c.tenants = map[captureKey]*unsmeta.ShapeStatRow{}, map[captureTimeout]bool{}, map[string]context.Context{}
	return rows, timeouts, tenants
}

// observeShape 记录一次 Record 查询；ctx 是请求 ctx（带租户）。
func (s *Service) observeShape(ctx context.Context, collectionID string, shape unsmeta.QueryShape, elapsed time.Duration, rows int64, err error) {
	if s == nil || collectionID == "" || unsmeta.AutoIndexModeOf(ctx) == unsmeta.AutoIndexModeOff {
		return
	}
	tenant := "1"
	workspaceID, parseErr := strconv.ParseInt(tenant, 10, 64)
	if parseErr != nil || workspaceID <= 0 {
		return
	}
	var fault *Fault
	timeout := errors.As(err, &fault) && fault.Code == "QUERY_TIMEOUT"
	if err != nil && !timeout {
		// 校验失败、权限不足等不是性能样本
		return
	}
	if !s.capture.add(ctx, tenant, workspaceID, collectionID, &shape, shape.Hash(), elapsed, rows, timeout) {
		s.startCapture()
	}
}

// observeWrite 记一次集合写入（写多读少的集合不建自动索引）
// observeWrites 一次请求（Execute）或一个调度单元写过的每个集合记一次写入。写入由仓储层在写 uns_record_change 时记下，
// 覆盖 Execute 和调度器里的全部 Record 写路径（nova、apply、Program、Source / Stream 采集作业等）；
// 不经这两处的入口（旧版 RPC、legacy bridge）不计。
func (s *Service) observeWrites(ctx context.Context, collectionIDs []string) {
	if s == nil || len(collectionIDs) == 0 || unsmeta.AutoIndexModeOf(ctx) == unsmeta.AutoIndexModeOff {
		return
	}
	tenant := "1"
	workspaceID, err := strconv.ParseInt(tenant, 10, 64)
	if err != nil || workspaceID <= 0 {
		return
	}
	started := true
	for _, collectionID := range collectionIDs {
		if collectionID != "" {
			started = s.capture.add(ctx, tenant, workspaceID, collectionID, nil, unsmeta.WritesShapeHash(), 0, 0, false) && started
		}
	}
	if !started {
		s.startCapture()
	}
}

func (s *Service) startCapture() {
	c := &s.capture
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return
	}
	c.started, c.stop = true, make(chan struct{})
	stop := c.stop
	c.done.Add(1)
	c.mu.Unlock()
	go func() {
		defer c.done.Done()
		ticker := time.NewTicker(captureFlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				s.flushCapture()
				return
			case <-ticker.C:
				s.flushCapture()
			}
		}
	}()
}

// stopCapture 停止写回循环，并把最后一批写回
func (s *Service) stopCapture() {
	c := &s.capture
	c.mu.Lock()
	if !c.started {
		c.mu.Unlock()
		return
	}
	c.started = false
	close(c.stop)
	c.mu.Unlock()
	c.done.Wait()
}

// flushCapture 把累积的统计按租户写回，并登记超时形状的快速通道
func (s *Service) flushCapture() {
	rows, timeouts, tenants := s.capture.take()
	for tenant, background := range tenants {
		ctx, cancel := context.WithTimeout(background, captureFlushTimeout)
		flush := unsmeta.FlushQueryShapeStats
		if s.capture.flushHook != nil {
			flush = s.capture.flushHook
		}
		if err := flush(ctx, rows[tenant]); err != nil {
			logx.WithContext(ctx).Errorf("UNS query shape flush tenant=%s: %v", tenant, err)
			cancel()
			continue
		}
		for _, item := range timeouts[tenant] {
			if err := unsmeta.RequestAutoIndexForShape(ctx, item.collection, item.hash); err != nil {
				logx.WithContext(ctx).Errorf("UNS query timeout request tenant=%s: %v", tenant, err)
				continue
			}
		}
		cancel()
	}
}

// captureRootKey 保存 Execute 入口的 ctx：查询在只读事务里执行，事务 ctx 不能带进后台，
// 写回和 $lookup 的索引请求从入口 ctx 派生（保留租户号和测试夹具绑定的根连接）。
type captureRootKey struct{}

func withCaptureRoot(ctx context.Context) context.Context {
	return context.WithValue(ctx, captureRootKey{}, ctx)
}

func captureRoot(ctx context.Context) context.Context {
	if root, ok := ctx.Value(captureRootKey{}).(context.Context); ok {
		return root
	}
	return ctx
}

// shapeCapture 是编译器顺带记下的顶层管线开头部分：连续的 $match（以及夹在中间的 $limit / $skip）和其中的 $sort。
// 方法都接受 nil 接收者（不采集时编译器照常调用）。
type shapeCapture struct {
	schema    *unsmeta.Schema
	matches   []any
	order     []RecordOrder
	leading   bool
	aggregate bool
}

func (c *shapeCapture) stage(op string) {
	if c == nil {
		return
	}
	switch op {
	case "$match", "$sort", "$limit", "$skip":
	case "$project", "$set", "$addFields", "$unset":
		c.leading = false
	default:
		c.leading, c.aggregate = false, true
	}
}

func (c *shapeCapture) match(filter map[string]any) {
	if c != nil && c.leading && len(filter) > 0 {
		c.matches = append(c.matches, filter)
	}
}

func (c *shapeCapture) sort(order []RecordOrder) {
	if c != nil && c.leading {
		c.order = order
	}
}

// pipelineShape 由编译时记下的条件生成形状；只处理 Record 集合的整集合查询。
func pipelineShape(kind string, q DataQuery, capture *shapeCapture) (unsmeta.QueryShape, bool) {
	if capture == nil || kind != "records" || q.RecordID != "" || q.sampleScope != nil || q.CollectionID == "" {
		return unsmeta.QueryShape{}, false
	}
	op := unsmeta.ShapeOpFind
	switch {
	case len(q.Pipeline) > 0 && q.Pipeline[len(q.Pipeline)-1]["$count"] != nil:
		op = unsmeta.ShapeOpCount
	case capture.aggregate:
		op = unsmeta.ShapeOpAggregate
	}
	filter := map[string]any{}
	if len(capture.matches) == 1 {
		filter = capture.matches[0].(map[string]any)
	} else if len(capture.matches) > 1 {
		filter["$and"] = capture.matches
	}
	order := make([]unsmeta.ShapeSort, 0, len(capture.order))
	for _, item := range capture.order {
		direction := strings.ToLower(item.Direction)
		if direction != "desc" {
			direction = "asc"
		}
		order = append(order, unsmeta.ShapeSort{Field: item.Field, Direction: direction})
	}
	return unsmeta.ShapeFromQuery(op, filter, order, capture.schema), true
}

// filterShape 是 updateMany / deleteMany 的形状
func filterShape(op string, raw json.RawMessage, schema *unsmeta.Schema) unsmeta.QueryShape {
	return unsmeta.ShapeFromQuery(op, shapeFilter(raw, 0), nil, schema)
}

// shapeFilter 只解析过滤条件的结构（字段、运算符、是否为 null），不解码查询值：
// 值一律换成占位 true（null 保留为 nil，等值 null 不算可索引条件）。
func shapeFilter(raw json.RawMessage, depth int) map[string]any {
	var fields map[string]json.RawMessage
	if depth > 4 || json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	out := make(map[string]any, len(fields))
	for key, value := range fields {
		switch {
		case key == "$and":
			var items []json.RawMessage
			if json.Unmarshal(value, &items) == nil {
				list := make([]any, 0, len(items))
				for _, item := range items {
					if m := shapeFilter(item, depth+1); m != nil {
						list = append(list, m)
					}
				}
				out[key] = list
			}
		case len(key) > 0 && key[0] == '$':
			out[key] = true
		default:
			out[key] = shapeValue(value)
		}
	}
	return out
}

func shapeValue(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return true
	}
	var ops map[string]json.RawMessage
	if json.Unmarshal(trimmed, &ops) != nil {
		return true
	}
	out := make(map[string]any, len(ops))
	for name, operand := range ops {
		if bytes.Equal(bytes.TrimSpace(operand), []byte("null")) {
			out[name] = nil
		} else {
			out[name] = true
		}
	}
	return out
}

// ObserveRecordWrites receives only successful outer transactions from the repository.
func (s *Service) ObserveRecordWrites(ctx context.Context, collectionIDs []string) {
	seen := map[string]bool{}
	ids := make([]string, 0, len(collectionIDs))
	for _, id := range collectionIDs {
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	s.observeWrites(ctx, ids)
}
