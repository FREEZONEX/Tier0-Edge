package sourcestream

import (
	"strings"
	"sync"
	"sync/atomic"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

// A point subscription belongs to an active Stream version, not the physical
// UA watch. Reopening a watch must not republish the last completed aggregate
// with only the server's initial value. Retain one timestamp per fixed point.
type pointMQTTSubscription struct {
	sole        atomic.Bool
	partitioned bool
	pin         *repo.CollectorDeployment
	version     repo.StreamVersion
	stream      repo.Stream
	definition  StreamDefinition
	manifest    *streamexec.ProgramManifest
	program     *opcuaRecordProgram
	resources   *sourceResourceIndex
	openedAt    int64
	mu          sync.Mutex
	windows     map[string]int64
}

// A candidate can keep its physical watch after activation. Pick the short
// window up front. This affects only buffering, never execution eligibility.
func (p ExecutionPlan) NeedsPointWindow() bool {
	if p.HasPointOutput() || p.HasPointMQTTSubscription() {
		return true
	}
	if !p.Candidate {
		return false
	}
	p.Candidate = false
	return p.compilePointMQTT() != nil
}

// PointMQTTTarget recognizes the action. The active plan checks the external
// asynchronous client and dispatch rechecks live grants before sending.
func (p ExecutionPlan) PointMQTTTarget() (alias, resource string, ok bool) {
	if p.pointMQTT == nil && p.compilePointMQTT() == nil {
		return "", "", false
	}
	b := p.Definition.programBindings()[1]
	return b.Alias, b.Resources[0], true
}

// Remove exactly the two generated publish lines and verify the complete
// remaining collector template. Editor metadata alone cannot authorize copying
// the whole input (a hand-edited script may redact or conditionally publish).
func (p ExecutionPlan) compilePointMQTT() *opcuaRecordProgram {
	code := p.Definition.Script.Code
	bindings := p.Definition.programBindings()
	if len(bindings) != 2 || bindings[0].Alias != "points" || bindings[1].Alias != "action1" ||
		bindings[1].Target != nil || len(bindings[1].Resources) != 1 || !strings.HasPrefix(bindings[1].Resources[0], "mqtt:") ||
		string(bindings[0].Acquisition["pointSchema"]) != "true" || len(bindings[0].Acquisition["discovery"]) != 0 ||
		len(code) > streamexec.MaxCodeBytes || containsSurrogateEscape([]byte(code)) ||
		!directOPCUAPointWorkflow(p) || !isDeferredMQTTPotentialPlan(p) {
		return nil
	}
	const handler = "\n  api.stream.onMessage("
	const ending = "\n  });\n};"
	setup := "\n  const mqtt = api.sources.use(\"action1\");" + handler
	resource, valid := opcuaProgramKey(bindings[1].Resources[0])
	base, ok := strings.CutSuffix(code, "\n    await mqtt.publish("+resource+", point);"+ending)
	if !valid || !ok || !strings.Contains(base, setup) {
		return nil
	}
	base = strings.Replace(base, setup, handler, 1) + ending
	b := bindings[0]
	if b.Target != nil || b.SourceID != p.Entry.SourceID || !streamexec.OPCUAResourceList(b.Resources) {
		return nil
	}
	program := &opcuaRecordProgram{fixed: true}
	uses := make([]string, len(p.Manifest.Topics))
	for i, topic := range p.Manifest.Topics {
		if topic != (streamexec.ProgramTopic{CollectionID: topic.CollectionID, Access: "write"}) || !topic.Valid() || !topic.Canonical() {
			return nil
		}
		program.outputs = append(program.outputs, topic.CollectionID)
		uses[i] = standardOutput(topic.CollectionID)
	}
	program.routed = strings.Contains(base, "\n  const outputs = [")
	if strings.Contains(base, "\n  const aliases = ") {
		if !standardPointProgram(base, b, program.outputs) {
			return nil
		}
		standardLiteral(base, "\n  const aliases = ", &program.aliases)
		if program.routed {
			raw, _ := standardLiteral(base, "\n  const routes = ", &program.routes)
			program.routes = opcuaRouteIndexes(raw, len(uses))
		}
		return program
	}
	// Large point tables keep the per-point route outside the JS source.
	program.options = p.Definition.opcuaPointOptions
	if program.options != nil && program.options.SourceID != b.SourceID {
		return nil
	}
	tpl := strings.TrimSuffix(strings.ReplaceAll(opcuaFixedRecordTemplate, "\r\n", "\n"), "\n")
	if program.routed {
		if program.options == nil {
			return nil
		}
		tpl = strings.Replace(tpl, `  const output = api.uns.use({"collectionId":{{collectionId}},"access":"write"});`, "  const outputs = ["+strings.Join(uses, ", ")+"];", 1)
		tpl = strings.Replace(tpl, "    const record = ", "    const output = outputs[context.opcuaPoint?.output];\n    if (!output) return;\n    const record = ", 1)
	} else if len(uses) == 1 {
		tpl = strings.Replace(tpl, "{{collectionId}}", standardJSON(program.outputs[0]), 1)
	} else {
		return nil
	}
	if base != tpl {
		return nil
	}
	return program
}

func (p *opcuaRecordProgram) fixedOutput(uri, node string) (int, bool) {
	if !p.routed {
		return 0, true
	}
	node = opcuaNamespaceIndex.ReplaceAllString(node, "")
	if p.options != nil {
		index := p.options.ByIdentity[[2]string{uri, node}].Output
		if index == nil || *index < 0 || *index >= len(p.outputs) {
			return 0, false
		}
		return *index, true
	}
	key, ok := opcuaProgramKey([]string{uri, node})
	index, found := p.routes[key]
	return index, ok && found
}

// HasPointMQTTSubscription is true only on the active watch catalog. The
// worker also checks the live Source delivery mode before splitting a window.
func (p ExecutionPlan) HasPointMQTTSubscription() bool { return p.pointMQTT != nil }

// Filter only the MQTT copy. Never modify storage inputs or consume a RAW
// receipt. Quality transitions and refreshes can share a sample timestamp.
func (p ExecutionPlan) PointMQTTInputs(inputs []SourceInput) []SourceInput {
	sub := p.pointMQTT
	if sub == nil {
		return nil
	}
	sub.mu.Lock()
	defer sub.mu.Unlock()
	result := make([]SourceInput, 0, len(inputs))
	for _, event := range inputs {
		data, _ := event.Data.(map[string]any)
		id, _ := data["recordId"].(string)
		good, goodOK := data["good"].(bool)
		schema, _ := data["sampleSchema"].(map[string]any)
		sample, _ := data["sample"].(map[string]any)
		if id == "" || !goodOK || schema == nil || (good || data["sample"] != nil) && sample == nil {
			continue
		}
		uri, _ := data["namespaceUri"].(string)
		node, _ := data["nodeId"].(string)
		if _, ok := sub.program.fixedOutput(uri, node); !ok {
			continue
		}
		if data["reason"] == "window" {
			if at, ok := pointFloat(data["sampleTime"]); ok && at > 0 {
				if sub.windows == nil {
					sub.windows = make(map[string]int64)
				}
				if sub.windows[event.ResourceRef] == int64(at) {
					continue
				}
				sub.windows[event.ResourceRef] = int64(at)
			}
		}
		result = append(result, event)
	}
	return result
}

func (s *Service) pointSubscription(ref ExecutionRef) *pointMQTTSubscription {
	ref.DetachedPointMQTT = false
	s.sourceIndexMu.Lock()
	defer s.sourceIndexMu.Unlock()
	return s.pointSubscribers[ref]
}
