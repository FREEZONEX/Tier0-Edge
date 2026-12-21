package unsmeta

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

// hypopg 验证。假想索引和隐藏索引只存在于当前数据库会话里，并且只影响普通 EXPLAIN；
// 经过 transaction 模式的 pooler 时，同一个事务才保证落在同一条服务端连接上，所以：
//   - 整个评估在一条连接的一个事务里（BEGIN … ROLLBACK），开头和结尾都 hypopg_reset() + hypopg_unhide_all_indexes()；
//   - 每一步套一个 SAVEPOINT，出错时先回到 savepoint 再继续，事务不会进入中止状态，结尾的 reset 一定能执行；
//   - 全部语句走简单查询协议、不带参数：EXPLAIN (GENERIC_PLAN) 的 $n 要原样交给服务端（扩展协议会要求绑定参数值，
//     pgx 的「简单协议」模式又会在客户端替换 $n）。所以直接用底层 pgconn 发送，值都以字面量拼入。
// collection_id 在代表语句里是字面量，部分索引谓词才能匹配。

// hypopgAvailable 当前租户库装了 hypopg（≥ 1.4 才有 hide_index）
func hypopgAvailable(db *gorm.DB) (bool, error) {
	var version string
	err := db.Raw("SELECT COALESCE((SELECT extversion FROM pg_extension WHERE extname='hypopg'),'')").Scan(&version).Error
	if err != nil || version == "" {
		return false, err
	}
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return false, nil
	}
	major, _ := strconv.Atoi(parts[0])
	minor, _ := strconv.Atoi(parts[1])
	return major > 1 || major == 1 && minor >= 4, nil
}

// hypoSession 是一次评估事务
type hypoSession struct {
	ctx   context.Context
	pg    *pgconn.PgConn
	saves int
}

// query 用简单查询协议执行一条语句，返回最后一个结果集的第一列
func (h *hypoSession) query(statement string) ([]string, error) {
	results, err := h.pg.Exec(h.ctx, statement).ReadAll()
	if err != nil {
		return nil, err
	}
	out := []string{}
	if len(results) > 0 {
		for _, row := range results[len(results)-1].Rows {
			if len(row) > 0 {
				out = append(out, string(row[0]))
			}
		}
	}
	return out, nil
}

// withHypoSession 从根连接池借一条连接，在一个只做评估的事务里执行 fn；结束时清掉假想索引和隐藏，并回滚事务。
// 回滚失败或连接状态不对时让连接池丢弃这条连接，不把残留的会话状态还回池里。
func withHypoSession(db *gorm.DB, fn func(*hypoSession) error) error {
	ctx := db.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(driverConn any) error {
		raw, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return errors.New("hypopg evaluation requires a pgx connection")
		}
		h := &hypoSession{ctx: ctx, pg: raw.Conn().PgConn()}
		if _, err := h.query("BEGIN; SET LOCAL statement_timeout='15s'; SELECT hypopg_reset(), hypopg_unhide_all_indexes()"); err != nil {
			// 开头的清理没成功，连接上可能留着别人的假想状态：同样丢弃
			return errors.Join(err, driver.ErrBadConn)
		}
		fnErr := fn(h)
		if _, resetErr := h.query(hypoFinalReset); resetErr != nil {
			// 假想索引和隐藏是会话级的，ROLLBACK 清不掉。不回滚、直接丢弃连接：直连时后端随之结束；
			// 经 PgBouncer（事务模式）时客户端在事务中断开，PgBouncer 关掉这条服务端连接，状态不会流到别的借用者
			return errors.Join(fnErr, resetErr, driver.ErrBadConn)
		}
		_, rollbackErr := h.query("ROLLBACK")
		return errors.Join(fnErr, rollbackErr, h.idle())
	})
}

// hypoFinalReset 是会话结束前的清理语句；测试可以换成会失败的语句
var hypoFinalReset = "SELECT hypopg_reset(), hypopg_unhide_all_indexes()"

// FailHypoResetForTest 让 hypopg 会话结束前的清理失败（不清理），返回恢复函数；只给测试用
func FailHypoResetForTest() func() {
	previous := hypoFinalReset
	hypoFinalReset = "SELECT 1/0"
	return func() { hypoFinalReset = previous }
}

// idle 确认连接已回到空闲（不在事务里）；否则返回 ErrBadConn 让连接池丢弃它
func (h *hypoSession) idle() error {
	if h.pg.IsClosed() || h.pg.TxStatus() != 'I' {
		return driver.ErrBadConn
	}
	return nil
}

// guarded 在 savepoint 里执行一步；失败时回到 savepoint，事务保持可用
func (h *hypoSession) guarded(fn func() error) error {
	h.saves++
	name := "hypo_" + strconv.Itoa(h.saves)
	if _, err := h.query("SAVEPOINT " + name); err != nil {
		return err
	}
	if err := fn(); err != nil {
		if _, rollback := h.query("ROLLBACK TO SAVEPOINT " + name); rollback != nil {
			return errors.Join(err, rollback)
		}
		return err
	}
	_, err := h.query("RELEASE SAVEPOINT " + name)
	return err
}

// create 建一个假想索引，返回它在计划里显示的名字
func (h *hypoSession) create(ddl string) (string, error) {
	var name string
	err := h.guarded(func() error {
		rows, err := h.query("SELECT indexname FROM hypopg_create_index(" + indexLiteral(ddl) + ")")
		if err == nil && len(rows) == 1 {
			name = rows[0]
		} else if err == nil {
			err = errors.New("hypopg_create_index returned no index")
		}
		return err
	})
	return name, err
}

// hide 在本次评估里隐藏一个真实索引
func (h *hypoSession) hide(indexName string) error {
	return h.guarded(func() error {
		_, err := h.query("SELECT hypopg_hide_index(to_regclass(" + indexLiteral("public."+indexName) + ")::oid) WHERE to_regclass(" + indexLiteral("public."+indexName) + ") IS NOT NULL")
		return err
	})
}

// unhideAll 取消本次评估的全部隐藏
func (h *hypoSession) unhideAll() error {
	return h.guarded(func() error {
		_, err := h.query("SELECT hypopg_unhide_all_indexes()")
		return err
	})
}

// explain 返回代表语句的通用计划总代价和用到的索引名
func (h *hypoSession) explain(statement string) (planCost, error) {
	var out planCost
	err := h.guarded(func() error {
		rows, err := h.query("EXPLAIN (GENERIC_PLAN, FORMAT JSON) " + statement)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return errors.New("unexpected EXPLAIN output")
		}
		out, err = parsePlan([]byte(rows[0]))
		return err
	})
	return out, err
}

// planCost 是一次 EXPLAIN 的总代价和计划里出现的索引
type planCost struct {
	Total   float64
	Indexes []string
}

func (p planCost) uses(names ...string) bool {
	for _, used := range p.Indexes {
		for _, name := range names {
			if used == name {
				return true
			}
		}
	}
	return false
}

// parsePlan 解析 EXPLAIN (FORMAT JSON) 的输出
func parsePlan(raw []byte) (planCost, error) {
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) == 0 {
		return planCost{}, errors.New("unexpected EXPLAIN output")
	}
	out := planCost{}
	out.Total, _ = plans[0].Plan["Total Cost"].(float64)
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if name, ok := node["Index Name"].(string); ok {
			out.Indexes = append(out.Indexes, name)
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if m, ok := child.(map[string]any); ok {
					walk(m)
				}
			}
		}
	}
	walk(plans[0].Plan)
	return out, nil
}

// AutoIndexDDL 用 queryIndexExpressions 生成自动索引的定义（不拼字段写法）；name 为空时给 hypopg 用。
func AutoIndexDDL(collectionID, name string, fields []QueryIndexField, schema *Schema) (string, error) {
	task := queryIndexTask{Type: "queryIndexTask", CollectionID: collectionID, Index: QueryIndex{Kind: "records", Type: "btree", Fields: fields}, Schema: schema}
	terms, err := queryIndexExpressions(task, false)
	if err != nil {
		return "", err
	}
	if name == "" {
		// hypopg 不对假想索引的表达式做常量折叠：jsonb_extract_path(data,'a') 的变长参数留成 ARRAY[...]，
		// 和查询折叠后的常量数组对不上，计划永远不用它。假想索引改写成等价的 VARIADIC 常量数组（真实索引不受影响）。
		for i := range terms {
			terms[i] = hypoVariadic(terms[i], fields)
		}
	} else {
		name = " " + name
	}
	return "CREATE INDEX" + name + " ON public.uns_record USING btree (" + strings.Join(terms, ",") + ") WHERE collection_id=" + indexLiteral(collectionID) + " AND deleted_at IS NULL", nil
}

// hypoVariadic 把 jsonb_extract_path(data,'a','b') 改写成 jsonb_extract_path(data,VARIADIC '{"a","b"}'::text[])
func hypoVariadic(term string, fields []QueryIndexField) string {
	for _, field := range fields {
		parts, err := ParseFieldPath(field.Field)
		if err != nil || len(parts) == 0 {
			continue
		}
		quoted := make([]string, len(parts))
		elements := make([]string, len(parts))
		for i, part := range parts {
			quoted[i] = indexLiteral(part)
			elements[i] = `"` + strings.ReplaceAll(strings.ReplaceAll(part, `\`, `\\`), `"`, `\"`) + `"`
		}
		original := "jsonb_extract_path(data," + strings.Join(quoted, ",") + ")"
		variadic := "jsonb_extract_path(data,VARIADIC " + indexLiteral("{"+strings.Join(elements, ",")+"}") + "::text[])"
		term = strings.ReplaceAll(term, original, variadic)
	}
	return term
}

// hypoVerdict 是一次候选验证的结果
type hypoVerdict struct {
	Accepted   bool
	CostBefore float64
	CostAfter  float64
	Reason     string
}

// hypoValidateCreate 验证新建候选：主形状的计划用上假想索引，且代价降到 1/ratio 以下。
func hypoValidateCreate(db *gorm.DB, collectionID string, fields []QueryIndexField, schema *Schema, shape QueryShape, ratio float64) (hypoVerdict, error) {
	ddl, err := AutoIndexDDL(collectionID, "", fields, schema)
	if err != nil {
		return hypoVerdict{}, err
	}
	statement := shapeExplainSQL(collectionID, shape)
	var verdict hypoVerdict
	err = withHypoSession(db, func(h *hypoSession) error {
		before, err := h.explain(statement)
		if err != nil {
			return err
		}
		name, err := h.create(ddl)
		if err != nil {
			return err
		}
		after, err := h.explain(statement)
		if err != nil {
			return err
		}
		verdict = hypoVerdict{CostBefore: before.Total, CostAfter: after.Total}
		switch {
		case !after.uses(name):
			verdict.Reason = "planNotUsingIndex"
		case after.Total*ratio >= before.Total:
			verdict.Reason = "costNotReduced"
		default:
			verdict.Accepted = true
		}
		return nil
	})
	return verdict, err
}

// hypoCostRatio 新建候选要求的代价降幅。假想的表达式索引没有统计信息，规划器按默认选择率（等值 0.5%）估算，
// 只有过滤、没有排序的形状，堆访问代价把可见收益压在 10 倍上下，所以这类形状按 5 倍判断；有排序的仍按 10 倍。
func hypoCostRatio(shape QueryShape) float64 {
	if len(shape.Sort) == 0 {
		return 5
	}
	return 10
}

// hypoValidateReplace 验证重建：旧索引隐藏、新索引为假想时，当前用到旧索引的每个形状都改用新索引且代价不涨（容差 5%）。
func hypoValidateReplace(db *gorm.DB, collectionID string, fields []QueryIndexField, schema *Schema, oldNames []string, shapes []QueryShape) (hypoVerdict, error) {
	if len(shapes) == 0 {
		return hypoVerdict{Reason: "noShapes"}, nil
	}
	ddl, err := AutoIndexDDL(collectionID, "", fields, schema)
	if err != nil {
		return hypoVerdict{}, err
	}
	verdict := hypoVerdict{Accepted: true}
	err = withHypoSession(db, func(h *hypoSession) error {
		before := make([]planCost, len(shapes))
		for i, shape := range shapes {
			if before[i], err = h.explain(shapeExplainSQL(collectionID, shape)); err != nil {
				return err
			}
		}
		for _, name := range oldNames {
			if err := h.hide(name); err != nil {
				return err
			}
		}
		name, err := h.create(ddl)
		if err != nil {
			return err
		}
		for i, shape := range shapes {
			if !before[i].uses(oldNames...) {
				continue
			}
			after, err := h.explain(shapeExplainSQL(collectionID, shape))
			if err != nil {
				return err
			}
			verdict.CostBefore += before[i].Total
			verdict.CostAfter += after.Total
			if !after.uses(name) || after.Total > before[i].Total*1.05 {
				verdict.Accepted, verdict.Reason = false, "shapeRegresses"
			}
		}
		return nil
	})
	return verdict, err
}

// hypoValidateHide 反向验证删除或换掉：隐藏 hidden 后，原来用到它们的形状必须改用 expect 里的索引（expect 为空时不要求）、
// 并且代价涨幅不超过 ratio 倍。
func hypoValidateHide(db *gorm.DB, collectionID string, hidden, expect []string, shapes []QueryShape, ratio float64) (hypoVerdict, error) {
	if len(shapes) == 0 {
		// 没有可比的查询形状：没有证据说明删了不会变慢，不能判通过
		return hypoVerdict{Reason: "noShapes"}, nil
	}
	verdict := hypoVerdict{Accepted: true}
	err := withHypoSession(db, func(h *hypoSession) error {
		before := make([]planCost, len(shapes))
		for i, shape := range shapes {
			var err error
			if before[i], err = h.explain(shapeExplainSQL(collectionID, shape)); err != nil {
				return err
			}
		}
		for _, name := range hidden {
			if err := h.hide(name); err != nil {
				return err
			}
		}
		for i, shape := range shapes {
			if !before[i].uses(hidden...) {
				continue
			}
			after, err := h.explain(shapeExplainSQL(collectionID, shape))
			if err != nil {
				return err
			}
			verdict.CostBefore += before[i].Total
			verdict.CostAfter += after.Total
			if len(expect) > 0 && !after.uses(expect...) || after.Total > before[i].Total*ratio {
				verdict.Accepted, verdict.Reason = false, "shapeRegresses"
			}
		}
		return h.unhideAll()
	})
	return verdict, err
}
