package unsv2

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"time"

	contextx "backend/internal/contextx"
	"backend/internal/domain/unsmeta"
)

// 自动索引（只优化 uns_record）的对外形状与控制台操作，合同见 backend/http/contracts/uns-v2/auto-index.mjs。
// 采集在 auto_index_capture.go，顾问、配额、列表与固定 / 禁用的数据读写在 unsmeta/auto_index_*.go。

// 自动索引开关（按租户）：off 不采集不执行；advise 只采集、只写建议；auto 采集、建议并执行。
const (
	AutoIndexModeOff    = unsmeta.AutoIndexModeOff
	AutoIndexModeAdvise = unsmeta.AutoIndexModeAdvise
	AutoIndexModeAuto   = unsmeta.AutoIndexModeAuto
)

// 各列表里慢查询形状的条数上限：App context 每个集合 5 条，describe 与控制台列表 20 条
const (
	appContextSlowShapes = 5
	consoleSlowShapes    = 20
)

// AutoIndexConfig 来自 unssvr 配置 UnsAutoIndex；Workspace* 按工作空间 ID 覆盖默认值。
type AutoIndexConfig struct {
	Mode           string
	WorkspaceModes map[int64]string
	// Location 是施工窗口（当地 0–6 点）的默认时区，空时 Asia/Shanghai
	Location           *time.Location
	WorkspaceLocations map[int64]*time.Location
}

// ValidAutoIndexMode 只接受三种开关
func ValidAutoIndexMode(mode string) bool {
	return mode == AutoIndexModeOff || mode == AutoIndexModeAdvise || mode == AutoIndexModeAuto
}

// SetAutoIndex 在服务初始化阶段注入开关与时区；非法值按默认 auto 处理，由配置加载处报错。
// unsmeta 的顾问、调度按租户号读取同一份设置（租户号就是工作空间 ID）。
func (s *Service) SetAutoIndex(config AutoIndexConfig) {
	modes := map[int64]string{}
	for id, mode := range config.WorkspaceModes {
		if id > 0 && ValidAutoIndexMode(mode) {
			modes[id] = mode
		}
	}
	if !ValidAutoIndexMode(config.Mode) {
		config.Mode = AutoIndexModeAuto
	}
	locations := map[int64]*time.Location{}
	for id, location := range config.WorkspaceLocations {
		if id > 0 && location != nil {
			locations[id] = location
		}
	}
	s.autoIndex = AutoIndexConfig{Mode: config.Mode, WorkspaceModes: modes, Location: config.Location, WorkspaceLocations: locations}
	current := s.autoIndex
	unsmeta.SetAutoIndexSettings(unsmeta.AutoIndexSettings{
		Mode: func(tenant string) string {
			id, _ := strconv.ParseInt(tenant, 10, 64)
			if mode, ok := current.WorkspaceModes[id]; ok {
				return mode
			}
			return current.Mode
		},
		Location: func(tenant string) *time.Location {
			id, _ := strconv.ParseInt(tenant, 10, 64)
			if location, ok := current.WorkspaceLocations[id]; ok {
				return location
			}
			return current.Location
		},
	})
}

// autoIndexMode 返回工作空间的自动索引开关；没有配置时默认 auto。
func (s *Service) autoIndexMode(workspaceID int64) string {
	if mode, ok := s.autoIndex.WorkspaceModes[workspaceID]; ok {
		return mode
	}
	if s.autoIndex.Mode == "" {
		return AutoIndexModeAuto
	}
	return s.autoIndex.Mode
}

// 对外视图与 unsmeta 共用同一组类型
type (
	AutoIndexFieldView        = unsmeta.AutoIndexFieldView
	AutoIndexSpecView         = unsmeta.AutoIndexSpecView
	AutoIndexView             = unsmeta.AutoIndexView
	SlowQuerySortField        = unsmeta.SlowQuerySortField
	SlowQueryAdvice           = unsmeta.SlowQueryAdvice
	SlowQueryShapeView        = unsmeta.SlowQueryShapeView
	AutoIndexDisabledSpecView = unsmeta.AutoIndexDisabledSpecView
	collectionAutoIndexInfo   = unsmeta.CollectionAutoIndexInfo
)

// 慢查询处理结论
const (
	SlowAdviceIndexed            = "indexed"
	SlowAdviceBuilding           = "building"
	SlowAdviceObserving          = "observing"
	SlowAdviceNotIndexable       = "notIndexable"
	SlowAdviceCollectionTooSmall = "collectionTooSmall"
	SlowAdviceWriteHeavy         = "writeHeavy"
	SlowAdviceQuotaFull          = "quotaFull"
	SlowAdviceDisabled           = "disabled"
	SlowAdviceCooldown           = "cooldown"
	SlowAdviceAdviseOnly         = "adviseOnly"
	SlowAdviceDeferred           = "deferred"
)

// collectionAutoIndexes 批量读取集合的自动索引、慢查询形状（每个集合最多 slowLimit 条）与禁用规格；调用方负责集合授权。
// 每个集合都有一项，各列表至少是空数组（合同要求必填）。
// 调用方有字段级读限制（MCP 受限凭据、WithDataQueryFieldPolicy）时，涉及不可读字段的慢查询形状、自动索引和禁用规格都不返回。
func (s *Service) collectionAutoIndexes(ctx context.Context, ids []string, slowLimit int) (map[string]collectionAutoIndexInfo, error) {
	out, err := unsmeta.CollectionAutoIndexes(ctx, ids, slowLimit)
	if err != nil {
		return nil, err
	}
	subject, _ := contextx.SubjectFrom(ctx)
	if _, restricted := ctx.Value(dataQueryFieldPolicyKey{}).(func(string, *unsmeta.Schema) error); !subject.MCPRestricted && !restricted {
		return out, nil
	}
	for id, info := range out {
		doc, err := definition(ctx, id)
		if err != nil {
			return nil, err
		}
		readable := func(paths ...string) bool {
			for _, path := range paths {
				if checkRecordOperationPolicy(ctx, doc.RecordSchema, path) != nil {
					return false
				}
			}
			return true
		}
		shapes := make([]unsmeta.SlowQueryShapeView, 0, len(info.SlowShapes))
		for _, shape := range info.SlowShapes {
			paths := append(append(append(append([]string{}, shape.Eq...), shape.In...), shape.Range...), shape.NoIndexable...)
			for _, field := range shape.Sort {
				paths = append(paths, field.Field)
			}
			if readable(paths...) {
				shapes = append(shapes, shape)
			}
		}
		indexes := make([]unsmeta.AutoIndexView, 0, len(info.AutoIndexes))
		for _, index := range info.AutoIndexes {
			if readable(autoIndexSpecPaths(index.Spec)...) {
				indexes = append(indexes, index)
			}
		}
		disabled := make([]unsmeta.AutoIndexDisabledSpecView, 0, len(info.DisabledSpecs))
		for _, spec := range info.DisabledSpecs {
			if readable(autoIndexSpecPaths(spec.Spec)...) {
				disabled = append(disabled, spec)
			}
		}
		info.SlowShapes, info.AutoIndexes, info.DisabledSpecs = shapes, indexes, disabled
		out[id] = info
	}
	return out, nil
}

func autoIndexSpecPaths(spec unsmeta.AutoIndexSpecView) []string {
	paths := make([]string, len(spec.Fields))
	for i, field := range spec.Fields {
		paths[i] = field.Field
	}
	return paths
}

func autoIndexOperation(name string) bool {
	return name == "autoIndexPin" || name == "autoIndexDisable"
}

type autoIndexPinRequest struct {
	CollectionID string `json:"collectionId"`
	IndexID      string `json:"indexId"`
	Action       string `json:"action"`
}

type autoIndexDisableRequest struct {
	CollectionID string               `json:"collectionId"`
	Fields       []AutoIndexFieldView `json:"fields"`
	Action       string               `json:"action"`
}

var autoIndexIDPattern = regexp.MustCompile(`^(auto|query)-index-[0-9a-f]{32}$`)

// executeAutoIndex 处理固定 / 禁用两个控制台操作：只给工作区会话和个人 API Key，App Key 与 MCP 一律拒绝。
func (s *Service) executeAutoIndex(ctx context.Context, operation string, raw []byte) (any, bool, error) {
	if !autoIndexOperation(operation) {
		return nil, false, nil
	}
	descriptor, registered := FindResourceOperation(operation)
	if !registered {
		return nil, true, problem("UNSUPPORTED_OPERATION", "auto index contract unavailable")
	}
	if _, err := validateResourceRequest(descriptor, raw); err != nil {
		return nil, true, err
	}
	actor, _ := contextx.SubjectFrom(ctx)
	if actor.APIKeyAppID != "" || actor.MCPRestricted {
		return nil, true, problem("FORBIDDEN", "auto index management requires a workspace session or personal API key")
	}
	if err := require(ctx, "uns.write"); err != nil {
		return nil, true, err
	}
	var pin autoIndexPinRequest
	var disable autoIndexDisableRequest
	var collectionID string
	switch operation {
	case "autoIndexPin":
		if err := Decode(raw, &pin); err != nil {
			return nil, true, err
		}
		if !autoIndexIDPattern.MatchString(pin.IndexID) {
			return nil, true, invalid("indexId", "auto index ID required")
		}
		if pin.Action != "pin" && pin.Action != "unpin" {
			return nil, true, invalid("action", "action must be pin or unpin")
		}
		collectionID = pin.CollectionID
	default:
		if err := Decode(raw, &disable); err != nil {
			return nil, true, err
		}
		if err := validateAutoIndexFields(disable.Fields); err != nil {
			return nil, true, err
		}
		if disable.Action != "disable" && disable.Action != "enable" {
			return nil, true, invalid("action", "action must be disable or enable")
		}
		collectionID = disable.CollectionID
	}
	if !unsmeta.ValidID(collectionID) {
		return nil, true, invalid("collectionId", "valid Collection ID required")
	}
	// 索引管理按集合定义的修改授权：只读、data_writer Key 都不行
	if err := mutationPermissions(ctx, Change{Action: "meta.replace", Kind: "collection", ID: Identity{ID: collectionID}}); err != nil {
		return nil, true, err
	}
	doc, err := definition(ctx, collectionID)
	if err != nil {
		return nil, true, classify(err)
	}
	if doc.RecordSchema == nil {
		return nil, true, problem("NOT_FOUND", "Record Collection not found")
	}
	if operation == "autoIndexPin" {
		view, err := unsmeta.PinAutoIndex(ctx, collectionID, pin.IndexID, pin.Action == "pin")
		if errors.Is(err, unsmeta.ErrAutoIndexNotFound) {
			return nil, true, &Fault{Code: "NOT_FOUND", Message: "auto index not found", Path: "indexId", ObjectKind: "autoIndex", ObjectID: pin.IndexID}
		}
		if err != nil {
			return nil, true, classify(err)
		}
		return view, true, nil
	}
	fields := make([]unsmeta.QueryIndexField, len(disable.Fields))
	for i, field := range disable.Fields {
		fields[i] = unsmeta.QueryIndexField{Field: field.Field, Direction: field.Direction, Form: field.Form}
	}
	result, err := unsmeta.SetAutoIndexSpecDisabled(ctx, collectionID, fields, disable.Action == "disable", actor.UserID)
	if err != nil {
		return nil, true, classify(err)
	}
	return result, true, nil
}

// validateAutoIndexFields 校验规格：1–3 列、字段路径合法且不重复、不是系统字段。
func validateAutoIndexFields(fields []AutoIndexFieldView) error {
	if len(fields) < 1 || len(fields) > unsmeta.AutoIndexMaxFields {
		return invalid("fields", "1 to "+strconv.Itoa(unsmeta.AutoIndexMaxFields)+" fields required")
	}
	seen := map[string]bool{}
	for _, field := range fields {
		parts, err := unsmeta.ParseFieldPath(field.Field)
		if err != nil || len(parts) == 0 || parts[0] == "_id" || parts[0] == "_meta" {
			return invalid("fields", "business field path required")
		}
		canonical := unsmeta.FormatFieldPath(parts)
		if seen[canonical] {
			return invalid("fields", "duplicate field: "+canonical)
		}
		seen[canonical] = true
	}
	return nil
}
