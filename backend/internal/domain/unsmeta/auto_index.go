package unsmeta

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// 自动索引只优化 public.uns_record：App 声明的唯一索引 由 App 负责（managedBy=app），
// 其余查询索引由平台按线上查询形状建、删、重建（managedBy=platform）。
const (
	// IndexOriginAuto 标记平台管理的索引任务；缺省 origin 是 App 声明的任务（兼容存量）
	IndexOriginAuto = "auto"
	// IndexManagedByApp App 自己负责的约束：唯一索引，以及暂不由平台接管的 Sample 查询索引
	IndexManagedByApp = "app"
	// IndexManagedByPlatform 平台按查询自动维护：Record 上非唯一 的声明只作提示
	IndexManagedByPlatform = "platform"
	// IndexFormJSON 过滤列写法：COALESCE(jsonb_extract_path(...),'null'::jsonb)，与过滤编译器一致
	IndexFormJSON = "json"
	// IndexFormScalar 排序列写法：(... #>> '{}')，数字 ::numeric、布尔 ::boolean，与排序编译器一致
	IndexFormScalar = "scalar"
	// AutoIndexMaxFields 自动索引最多 3 列（等值 → 排序 → 一个范围）
	AutoIndexMaxFields = 3
	// autoIndexIDPrefix 自动索引任务 ID 前缀；接管的存量任务保留原来的 query-index- ID 和物理名
	autoIndexIDPrefix = "auto-index-"
	// AutoIndexNamePrefix 自动索引物理名前缀，与声明的 qi_ / ux_ 区分；一个任务只建一个物理索引
	AutoIndexNamePrefix = "qa_"
)

// AutoIndexReason 记录为哪类查询建的索引；只有查询形状哈希与统计，不含业务值。
type AutoIndexReason struct {
	ShapeHash   string  `json:"shapeHash"`
	Calls       int64   `json:"calls"`
	P95BeforeMs float64 `json:"p95BeforeMs"`
	Timeouts    int64   `json:"timeouts"`
}

// IndexManagedBy 判断一条声明由谁负责：只有 Record 上的非唯一 声明交给平台。
func IndexManagedBy(spec IndexSpec) string {
	if spec.Unique || spec.ExpireAfterSeconds > 0 || spec.TargetKind() != "records" {
		return IndexManagedByApp
	}
	return IndexManagedByPlatform
}

// IsAutoQueryIndexID 自动新建的任务（不含接管的存量任务）
func IsAutoQueryIndexID(id string) bool { return strings.HasPrefix(id, autoIndexIDPrefix) }

// autoQueryIndexID 与 queryIndexID 同样只对影响物理表达式的输入哈希（集合、列、方向、写法、列类型），
// 前缀不同，保证不会和声明任务撞 ID。
func autoQueryIndexID(collectionID string, index QueryIndex, schema *Schema) string {
	return autoIndexIDPrefix + strings.TrimPrefix(queryIndexID(collectionID, index, schema), "query-index-")
}

// AutoIndexSpecKey 是集合内一个自动索引规格（列、方向、写法）的稳定键：禁用、7 天冷却、一键重建都按它匹配，
// 与列类型无关，字段类型变化后禁用仍然有效。
func AutoIndexSpecKey(fields []QueryIndexField) string {
	normalized := make([]QueryIndexField, len(fields))
	for i, field := range fields {
		parts, _ := ParseFieldPath(field.Field)
		direction := strings.ToLower(field.Direction)
		if direction == "" {
			direction = "asc"
		}
		form := field.Form
		if form == "" {
			form = IndexFormJSON
		}
		normalized[i] = QueryIndexField{Field: FormatFieldPath(parts), Direction: direction, Form: form}
	}
	raw, _ := json.Marshal(normalized)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}
