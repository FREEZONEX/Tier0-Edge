package sourcestream

import (
	"encoding/json"
	"strconv"
	"strings"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

// ProgramSourceBinding is the common public Source binding. The interpreter
// receives a trusted alias table only after native revision/permission checks.
type ProgramSourceBinding struct {
	Alias          string                     `json:"alias,omitempty"`
	SourceID       string                     `json:"sourceId,omitempty"`
	ConfigRevision int64                      `json:"configRevision,omitempty"`
	Target         *ProgramSourceTarget       `json:"target,omitempty"`
	Resources      []string                   `json:"resources,omitempty"`
	Acquisition    map[string]json.RawMessage `json:"acquisition,omitempty"`
}
type ProgramSourceTarget struct {
	FleetNodeID    string `json:"fleetNodeId"`
	SourceID       string `json:"sourceId"`
	ConfigRevision int64  `json:"configRevision"`
}

func (d StreamDefinition) programBindings() []ProgramSourceBinding {
	if d.ProgramSources != nil {
		return d.ProgramSources
	}
	return d.ProgramSourceBindings
}
func (d StreamDefinition) sourceAliases() map[string]streamexec.ProgramSource {
	aliases := map[string]streamexec.ProgramSource{}
	counts := d.programSourceBindingCounts()
	for _, binding := range d.programBindings() {
		if binding.Alias == "" {
			continue
		}
		resources := append([]string{}, binding.Resources...)
		id := binding.executionSourceID()
		aliases[binding.Alias] = streamexec.ProgramSource{ID: id, Alias: binding.aliasForManifest(counts[id]), Resources: resources}
	}
	return aliases
}
func (d StreamDefinition) programSourceBindingCounts() map[string]int {
	counts := make(map[string]int)
	for _, binding := range d.programBindings() {
		counts[binding.executionSourceID()]++
	}
	return counts
}

func (b ProgramSourceBinding) aliasForManifest(count int) string {
	// Preserve the manifest and digest of existing single bindings.
	if count > 1 {
		return b.Alias
	}
	return ""
}

func (d StreamDefinition) validateProgramBindings() error {
	if d.ProgramSources != nil && d.ProgramSourceBindings != nil {
		return invalid("sources", "mutuallyExclusive")
	}
	bindings := d.programBindings()
	if len(bindings) > 64 {
		return invalid("sources", "outOfRange")
	}
	seen := map[string]bool{}
	ids := map[string]ProgramSourceBinding{}
	for _, binding := range bindings {
		if binding.Target != nil {
			if binding.SourceID != "" || binding.ConfigRevision != 0 || !binding.Target.valid() || binding.Alias == "" || len(binding.Resources) == 0 {
				return invalid("target", "invalidOrMutuallyExclusive")
			}
			binding.SourceID = binding.executionSourceID()
			binding.ConfigRevision = 1
		}
		id, err := strconv.ParseInt(binding.SourceID, 10, 64)
		if err != nil || id < 1 || strconv.FormatInt(id, 10) != binding.SourceID || binding.ConfigRevision < 1 {
			return repo.ErrInvalidArgument
		}
		if previous, ok := ids[binding.SourceID]; ok && (previous.Alias == "" || binding.Alias == "" || previous.ConfigRevision != binding.ConfigRevision) {
			return invalid("sources.alias", "ambiguousSourceBinding")
		}
		ids[binding.SourceID] = binding
		if d.ProgramSources != nil || binding.Alias != "" {
			if !streamexec.ValidSourceAlias(binding.Alias) || seen[binding.Alias] {
				return invalid("sources.alias", "invalidOrDuplicate")
			}
			seen[binding.Alias] = true
		}
		refs := map[string]bool{}
		for _, ref := range binding.Resources {
			if strings.TrimSpace(ref) == "" || len(ref) > 2048 || refs[ref] {
				return invalid("sources.resources", "invalidOrDuplicate")
			}
			refs[ref] = true
		}
		if !streamexec.ValidResourceCount(binding.Resources) {
			return repo.ErrInvalidArgument
		}
		// 协议字段及资源边界在读取所选 Source 修订后校验。
	}
	return nil
}

// Only persisted immutable releases may use the retired flat script shape.
// This projection never writes or rehashes historical document bytes.
func decodeStoredProgram(raw []byte, target *StreamDefinition) error {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return repo.ErrInvalidArgument
	}
	var code string
	legacy := false
	if json.Unmarshal(object["script"], &code) == nil {
		legacy = true
		timeout := streamexec.DefaultProgramTimeoutMs
		if value, ok := object["timeoutMs"]; ok && json.Unmarshal(value, &timeout) != nil {
			return repo.ErrInvalidArgument
		}
		script, _ := json.Marshal(ScriptDefinition{Code: code, TimeoutMs: timeout})
		object["script"] = script
		delete(object, "timeoutMs")
		converted, err := json.Marshal(object)
		if err != nil {
			return err
		}
		raw = converted
	}
	err := json.Unmarshal(raw, target)
	target.legacyProgram = legacy
	return err
}
