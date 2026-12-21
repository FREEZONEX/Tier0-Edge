package unsmeta

import (
	"strings"
	"testing"

	assert "github.com/stretchr/testify/require"
)

func TestShapeHashIgnoresOrderAndTypes(t *testing.T) {
	a := QueryShape{Op: "find", Eq: []string{"b", "a"}, Types: map[string]string{"a": "string"}}
	b := QueryShape{Op: "find", Eq: []string{"a", "b", "a"}}
	assert.Equal(t, a.Hash(), b.Hash())
	assert.Len(t, a.Hash(), 32)
	assert.NotEqual(t, a.Hash(), QueryShape{Op: "count", Eq: []string{"a", "b"}}.Hash())
	// 排序方向参与哈希
	assert.NotEqual(t, QueryShape{Op: "find", Sort: []ShapeSort{{"x", "asc"}}}.Hash(), QueryShape{Op: "find", Sort: []ShapeSort{{"x", "desc"}}}.Hash())
	// 等值 null（记为 $eq）、$ne、$or 不是可索引条件
	shape := ShapeFromQuery("find", map[string]any{"a": nil, "b": map[string]any{"$ne": true}, "$or": true, "c": map[string]any{"$gt": true, "$eq": true}}, nil, nil)
	assert.Equal(t, []string{"c"}, shape.Eq)
	assert.Equal(t, []string{"$eq", "$ne", "$or"}, shape.NoIndexable)
	assert.False(t, ShapeFromQuery("find", map[string]any{"$or": true}, nil, nil).Indexable())
}

func TestShapeCandidateESR(t *testing.T) {
	shape := QueryShape{Op: "find", Eq: []string{"status"}, In: []string{"kind"}, Range: []string{"amount"}, Sort: []ShapeSort{{"createdAt", "desc"}}}
	assert.Equal(t, []QueryIndexField{{"status", "asc", "json"}, {"createdAt", "desc", "scalar"}, {"kind", "asc", "json"}}, ShapeCandidate(shape))
	// 没有排序时 $in 当等值；系统字段不进自动索引
	assert.Equal(t, []QueryIndexField{{"kind", "asc", "json"}, {"amount", "asc", "json"}}, ShapeCandidate(QueryShape{Op: "find", Eq: []string{"_id"}, In: []string{"kind"}, Range: []string{"amount"}}))
	assert.Empty(t, ShapeCandidate(QueryShape{Op: "find", Sort: []ShapeSort{{"_meta.createdAt", "desc"}}}))
}

func TestCoversCandidate(t *testing.T) {
	j := func(f string) QueryIndexField { return QueryIndexField{f, "asc", "json"} }
	s := func(f, d string) QueryIndexField { return QueryIndexField{f, d, "scalar"} }
	existing := []QueryIndexField{j("a"), j("b"), s("c", "desc")}
	assert.True(t, coversCandidate(existing, []QueryIndexField{j("a")}))
	assert.True(t, coversCandidate(existing, []QueryIndexField{j("b"), j("a")}), "前导等值列可以换顺序")
	assert.True(t, coversCandidate(existing, []QueryIndexField{j("a"), j("b"), s("c", "desc")}))
	assert.False(t, coversCandidate(existing, []QueryIndexField{j("a"), s("c", "desc")}), "中间缺列不能用")
	assert.False(t, coversCandidate(existing, []QueryIndexField{s("a", "asc")}), "写法不同")
	assert.True(t, coversCandidate([]QueryIndexField{s("c", "desc"), s("d", "asc")}, []QueryIndexField{s("c", "asc"), s("d", "desc")}), "整体反向可以用")
	assert.False(t, coversCandidate([]QueryIndexField{s("c", "desc"), s("d", "asc")}, []QueryIndexField{s("c", "asc"), s("d", "asc")}))
	// 声明的普通索引是 _j / _v 一对
	pair := indexSpecFields("query-index-x", QueryIndex{Kind: "records", Type: "btree", Fields: []QueryIndexField{{Field: "a", Direction: "asc"}}})
	assert.Equal(t, [][]QueryIndexField{{j("a")}, {s("a", "asc")}}, pair)
}

func TestShapeP95FromHistogram(t *testing.T) {
	histogram := make([]int64, ShapeHistogramSize)
	histogram[ShapeHistogramBucket(3)] = 90
	histogram[ShapeHistogramBucket(400)] = 10
	// 第 95 个落在 (200, 450] 格（上界被最大耗时截到 450）的一半处
	assert.Equal(t, 325.0, shapeP95(histogram, 450), "格内线性插值，上界不超过最大耗时")
	histogram[ShapeHistogramBucket(400)] = 4
	assert.Equal(t, 5.0, shapeP95(histogram, 450), "落在格的最后一个取格上界")
	histogram[ShapeHistogramSize-1] = 1000
	assert.InDelta(t, 19460.0, shapeP95(histogram, 20000), 1e-9, "最后一格在 10 s 和最大耗时之间插值")
	assert.Equal(t, 10000.0, shapeP95(histogram, 0), "没记最大耗时的最后一格取下界")
	assert.Equal(t, 0.0, shapeP95(make([]int64, ShapeHistogramSize), 0))
	// 审查例子：100 次都在 (500, 1000]、最慢 900 ms，以前报 1000，现在 500 + 400 × 0.95 = 880
	uniform := make([]int64, ShapeHistogramSize)
	uniform[ShapeHistogramBucket(880)] = 100
	assert.InDelta(t, 880.0, shapeP95(uniform, 900), 1e-9)
	// 最大耗时低于该格下界（统计不一致）时取最大耗时
	assert.Equal(t, 300.0, shapeP95(uniform, 300))
}

func TestAutoIndexDDLAndHypotheticalForm(t *testing.T) {
	schema := &Schema{Type: "object", Properties: map[string]Schema{"status": {Type: "string"}, "createdAt": {Type: "number"}, "it's": {Type: "string"}}}
	fields := []QueryIndexField{{"status", "asc", "json"}, {"createdAt", "desc", "scalar"}, {"it's", "asc", "json"}}
	real, err := AutoIndexDDL("orders", "qa_x", fields, schema)
	assert.NoError(t, err)
	assert.Equal(t, `CREATE INDEX qa_x ON public.uns_record USING btree ((COALESCE(jsonb_extract_path(data,'status'),'null'::jsonb)) ASC NULLS LAST,(((jsonb_extract_path(data,'createdAt') #>> '{}'))::numeric) DESC NULLS LAST,(COALESCE(jsonb_extract_path(data,'it''s'),'null'::jsonb)) ASC NULLS LAST) WHERE collection_id='orders' AND deleted_at IS NULL`, real)
	hypo, err := AutoIndexDDL("orders", "", fields, schema)
	assert.NoError(t, err)
	assert.Contains(t, hypo, `jsonb_extract_path(data,VARIADIC '{"status"}'::text[])`)
	assert.Contains(t, hypo, `jsonb_extract_path(data,VARIADIC '{"it''s"}'::text[])`)
	assert.NotContains(t, hypo, "jsonb_extract_path(data,'")
	// 代表语句：collection_id 是字面量，值都是 $n
	sql := shapeExplainSQL("orders", QueryShape{Op: "find", Eq: []string{"status"}, Range: []string{"createdAt"}, Sort: []ShapeSort{{"createdAt", "desc"}}, Types: map[string]string{"createdAt": "number"}})
	assert.True(t, strings.HasPrefix(sql, "SELECT r.id FROM public.uns_record AS r WHERE r.collection_id='orders' AND r.deleted_at IS NULL AND COALESCE(jsonb_extract_path(r.data,'status'),'null'::jsonb) = $1::jsonb"), sql)
	assert.Contains(t, sql, "$3::jsonb AND COALESCE(jsonb_typeof(jsonb_extract_path(r.data,'createdAt'))='number',FALSE))")
	assert.True(t, strings.HasSuffix(sql, "ORDER BY ((jsonb_extract_path(r.data,'createdAt') #>> '{}'))::numeric DESC NULLS LAST,r.id LIMIT 20"), sql)
}

// 隐藏验证、替换验证没有可比的形状时不能判通过（不连数据库）
func TestHypoValidationNeedsShapes(t *testing.T) {
	verdict, err := hypoValidateHide(nil, "orders", []string{"qa_x"}, nil, nil, 10)
	assert.NoError(t, err)
	assert.False(t, verdict.Accepted)
	assert.Equal(t, "noShapes", verdict.Reason)
	verdict, err = hypoValidateReplace(nil, "orders", []QueryIndexField{{"a", "asc", "json"}}, nil, []string{"qa_x"}, nil)
	assert.NoError(t, err)
	assert.False(t, verdict.Accepted)
}
