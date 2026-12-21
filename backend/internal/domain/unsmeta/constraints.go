package unsmeta

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// IndexSpec 使用 Nova 的业务字段路径；target 仅为 Sample 查询索引扩展。
// 省略 target 时作用于 Record，唯一索引只允许用于 Record。
type IndexSpec struct {
	Path               string   `json:"path,omitempty"`
	Paths              []string `json:"paths,omitempty"`
	Kind               string   `json:"kind,omitempty"`
	Unique             bool     `json:"unique,omitempty"`
	Target             string   `json:"target,omitempty"`
	ExpireAfterSeconds int      `json:"expireAfterSeconds,omitempty"`
}

const (
	TTLMinSeconds       = 60
	TTLMaxSeconds       = 31536000
	TTLMaxPerCollection = 1
)

type RecordTTL struct {
	Path               string `json:"path"`
	ExpireAfterSeconds int    `json:"expireAfterSeconds"`
}

func (d Document) TTL() *RecordTTL {
	for _, spec := range d.Indexes {
		if spec.ExpireAfterSeconds > 0 {
			return &RecordTTL{Path: spec.AllPaths()[0], ExpireAfterSeconds: spec.ExpireAfterSeconds}
		}
	}
	return nil
}

func (s IndexSpec) AllPaths() []string {
	if len(s.Paths) > 0 {
		return s.Paths
	}
	return []string{s.Path}
}
func (s IndexSpec) EffectiveKind() string {
	if s.Kind == "" {
		return "btree"
	}
	return s.Kind
}
func (s IndexSpec) TargetKind() string {
	if s.Target == "" {
		return "records"
	}
	return s.Target
}
func (s IndexSpec) normalized() IndexSpec {
	s.Paths = append([]string(nil), s.AllPaths()...)
	s.Path = ""
	for i, path := range s.Paths {
		parts, _ := ParseFieldPath(path)
		s.Paths[i] = FormatFieldPath(parts)
	}
	s.Kind, s.Target = s.EffectiveKind(), s.TargetKind()
	if s.ExpireAfterSeconds > 0 {
		// TTL uses a dedicated App-owned index. Changing its lifetime does
		// not change the index ordering or require a rebuild.
		s.ExpireAfterSeconds = 1
	}
	return s
}
func indexSpecKey(s IndexSpec) string {
	raw, _ := json.Marshal(s.normalized())
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

// IndexDefinitionKey identifies the declared access path independently of
// retention. This lets a compatible App declaration extend the existing TTL.
func IndexDefinitionKey(s IndexSpec) string {
	s.ExpireAfterSeconds = 0
	return indexSpecKey(s)
}

// IndexState 公开已授权 Collection 的规格及状态，不包含数据库诊断中的业务值。
// ManagedBy 与 spec 并列：老 SDK 严格比对 spec 的键，不能把新字段放进 spec。
type IndexState struct {
	Name      string    `json:"name"`
	Spec      IndexSpec `json:"spec"`
	State     string    `json:"state"`
	Error     string    `json:"error,omitempty"`
	ManagedBy string    `json:"managedBy"`
}

func ValidateIndexes(d Document) error {
	// 不再限制每集合声明数；只挡住明显异常的请求，物理索引由租户 500 的配额约束
	if len(d.Indexes) > WorkspaceIndexLimit {
		return ErrSchema
	}
	seen := map[string]bool{}
	ttlCount := 0
	for _, spec := range d.Indexes {
		if spec.Path != "" && len(spec.Paths) > 0 || len(spec.AllPaths()) > 3 {
			return ErrSchema
		}
		kind, target := spec.EffectiveKind(), spec.TargetKind()
		if kind != "btree" && kind != "gin" || target != "records" && target != "samples" || spec.Unique && (kind != "btree" || target != "records") || kind == "gin" && len(spec.AllPaths()) != 1 {
			return ErrSchema
		}
		if spec.ExpireAfterSeconds != 0 {
			ttlCount++
			if ttlCount > TTLMaxPerCollection || spec.ExpireAfterSeconds < TTLMinSeconds || spec.ExpireAfterSeconds > TTLMaxSeconds ||
				len(spec.AllPaths()) != 1 || spec.Unique || kind != "btree" || target != "records" {
				return ErrSchema
			}
		}
		paths := map[string]bool{}
		for _, path := range spec.AllPaths() {
			parts, err := ParseFieldPath(path)
			if err != nil || len(parts) == 0 || parts[0] == "_id" || parts[0] == "_meta" {
				return ErrSchema
			}
			canonical := FormatFieldPath(parts)
			if paths[canonical] {
				return ErrSchema
			}
			paths[canonical] = true
			field, ok := SchemaField(queryIndexSchema(d, target), parts)
			if !ok || kind == "gin" && field.Type != "array" && field.Type != "object" ||
				spec.ExpireAfterSeconds != 0 && field.Type != "integer" {
				return ErrSchema
			}
		}
		key := indexSpecKey(spec)
		if seen[key] {
			return ErrSchema
		}
		seen[key] = true
	}
	return nil
}

// 内部任务复用索引编译结构，对外仅接受 indexes 声明。
func queryIndexes(d Document) []QueryIndex {
	out := make([]QueryIndex, 0, len(d.Indexes))
	for _, spec := range d.Indexes {
		index := QueryIndex{Name: indexSpecKey(spec), Kind: spec.TargetKind(), Type: spec.EffectiveKind(), Unique: spec.Unique, Spec: spec}
		if index.Spec.ExpireAfterSeconds > 0 {
			index.Spec.ExpireAfterSeconds = 1
		}
		for _, path := range spec.AllPaths() {
			index.Fields = append(index.Fields, QueryIndexField{Field: path, Direction: "asc"})
		}
		out = append(out, index)
	}
	return out
}
func IndexStates(states []QueryIndexState, d Document) []IndexState {
	out := make([]IndexState, 0, len(states))
	for _, state := range states {
		spec, declared := state.Spec, false
		for _, current := range d.Indexes {
			if indexSpecKey(current) == state.Name {
				spec, declared = current, true
				break
			}
		}
		item := IndexState{Name: state.Name, Spec: spec, State: state.Status, Error: state.ErrorCode, ManagedBy: IndexManagedBy(spec)}
		if state.legacy {
			// 自动索引关着：声明的索引都按声明建，由 App 负责，状态照实报告
			item.ManagedBy = IndexManagedByApp
		} else if declared && item.ManagedBy == IndexManagedByPlatform {
			// 平台管理的声明只是提示：物理上建不建、建成什么样由平台决定，老 SDK 的 assertIndexesReady 要求它报 ready。
			// 已不在声明里、仍在清理的旧任务照实报告。
			item.State, item.Error = "ready", ""
		}
		out = append(out, item)
	}
	return out
}
