package sourcestream

import (
	_ "embed"
	"encoding/json"
	"reflect"
	"strings"

	"backend/internal/streamexec"
)

//go:embed opcua_fixed_record_program.js.tmpl
var opcuaFixedRecordTemplate string

// Only the exact fixed-point single-collection program from the wizard is
// admitted. The frozen manifest, local collection and Source grant still apply.
func compileOPCUARecordProgram(def StreamDefinition, manifest streamexec.ProgramManifest) *opcuaRecordProgram {
	bindings := def.programBindings()
	if len(bindings) != 1 || len(bindings[0].Acquisition["discovery"]) > 0 {
		return compileOPCUAFolderProgram(def, manifest)
	}
	binding := bindings[0]
	if binding.Alias != "points" || binding.Target != nil || string(binding.Acquisition["pointSchema"]) != "true" ||
		!streamexec.OPCUAResourceList(binding.Resources) || len(manifest.Sources) != 1 || len(manifest.Entries) != 1 || len(manifest.Topics) != 1 {
		return nil
	}
	src := streamexec.ProgramSource{ID: binding.SourceID, Resources: binding.Resources}
	entry := streamexec.ProgramEntry{ID: "collect", Kind: "source-event", SourceID: src.ID, ResourceRefs: src.Resources}
	topic := manifest.Topics[0]
	if !reflect.DeepEqual(src, manifest.Sources[0]) || !reflect.DeepEqual(entry, manifest.Entries[0]) ||
		topic != (streamexec.ProgramTopic{CollectionID: topic.CollectionID, Access: "write"}) || !topic.Valid() || !topic.Canonical() || topic.CollectionID == "" {
		return nil
	}
	target, _ := json.Marshal(topic.CollectionID)
	if strings.Replace(strings.TrimSuffix(strings.ReplaceAll(opcuaFixedRecordTemplate, "\r\n", "\n"), "\n"), "{{collectionId}}", string(target), 1) != def.Script.Code {
		return nil
	}
	options := def.opcuaPointOptions
	if len(def.Extensions["opcuaPointOptions"]) != 0 && (options == nil || options.SourceID != src.ID) {
		return nil
	}
	return &opcuaRecordProgram{fixed: true, outputs: []string{topic.CollectionID}, options: options}
}
