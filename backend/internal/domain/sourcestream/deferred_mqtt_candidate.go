package sourcestream

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"backend/internal/repo"
	"backend/internal/streamexec"
)

func isDeferredMQTTPotentialPlan(plan ExecutionPlan) bool {
	if plan.Candidate || plan.StreamID <= 0 || plan.VersionID <= 0 || plan.SourceID <= 0 || plan.SourceRevision <= 0 || plan.Entry == nil || plan.Manifest == nil {
		return false
	}
	manifest := plan.Manifest
	if len(manifest.Entries) != 1 || manifest.Entries[0].Kind != "source-event" || manifest.Entries[0].Request != nil ||
		plan.EntryID != manifest.Entries[0].ID || plan.Entry.ID != plan.EntryID || plan.Entry.SourceID != strconv.FormatInt(plan.SourceID, 10) ||
		manifest.Entries[0].SourceID != plan.Entry.SourceID || !sameStrings(plan.Entry.ResourceRefs, manifest.Entries[0].ResourceRefs) ||
		len(plan.Entry.ResourceRefs) == 0 || len(manifest.Sources) != 2 || len(manifest.Topics) == 0 {
		return false
	}
	for _, topic := range manifest.Topics {
		if topic.CollectionID == "" || topic.Access != "write" || topic.Location != "" || topic.TopicID != "" {
			return false
		}
	}
	def := plan.Definition
	if !def.IsCompleteProgram() || def.validateProgramBindings() != nil || len(def.programBindings()) != 2 {
		return false
	}
	inputFound := false
	for _, binding := range def.programBindings() {
		if binding.SourceID == strconv.FormatInt(plan.SourceID, 10) && binding.ConfigRevision == plan.SourceRevision {
			inputFound = true
		}
	}
	if !inputFound {
		return false
	}
	for alias, source := range def.sourceAliases() {
		if source.ID != strconv.FormatInt(plan.SourceID, 10) && streamexec.StatelessDeferredMQTTProgram(def.Script.Code, map[string]bool{alias: true}) {
			return true
		}
	}
	return false
}

func deferredMQTTBatchCandidate(version repo.StreamVersion, inputSourceID int64, sources []repo.Source) map[string]streamexec.ProgramSource {
	return deferredMQTTBatchCandidateWithDefinition(version, inputSourceID, sources, nil)
}

func deferredMQTTBatchCandidateWithDefinition(version repo.StreamVersion, inputSourceID int64, sources []repo.Source, description *deferredProgramDescription) map[string]streamexec.ProgramSource {
	return deferredMQTTBatchCandidateUsingDefinition(version, inputSourceID, sources, nil, description)
}

func deferredMQTTBatchCandidateUsingDefinition(version repo.StreamVersion, inputSourceID int64, sources []repo.Source, frozenDefinition *StreamDefinition, resultDescription *deferredProgramDescription) map[string]streamexec.ProgramSource {
	manifest, err := version.ProgramV2Manifest()
	if err != nil || version.EngineerAcquisition() || len(manifest.Sources) != 2 || len(manifest.Entries) != 1 ||
		manifest.Entries[0].Kind != "source-event" || manifest.Entries[0].SourceID != strconv.FormatInt(inputSourceID, 10) || len(manifest.Topics) == 0 {
		return nil
	}
	for _, topic := range manifest.Topics {
		if topic.CollectionID == "" || topic.Access != "write" || topic.Location != "" || topic.TopicID != "" {
			return nil
		}
	}
	var description deferredProgramDescription
	var valid bool
	if frozenDefinition == nil {
		description, valid = cachedDeferredProgramDescription(version.Document)
	} else {
		description, valid = describeDeferredProgram(*frozenDefinition)
	}
	if !valid {
		return nil
	}
	snapshots, err := version.Sources()
	if err != nil || len(snapshots) != 2 || len(sources) != 2 {
		return nil
	}
	if version.ValidateProgramExecutionSources(sources) != nil {
		return nil
	}
	for i, declared := range manifest.Sources {
		found := false
		for _, source := range sources {
			if strconv.FormatInt(source.ID, 10) == declared.ID && source.ID == snapshots[i].SourceID &&
				source.ConfigRevision == snapshots[i].ConfigRevision && snapshots[i].ConfigRevision > 0 &&
				snapshots[i].Alias == declared.Key() && slices.Equal(snapshots[i].Resources, declared.Resources) {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	aliases := description.aliases
	for i, declared := range manifest.Sources {
		if declared.ID == strconv.FormatInt(inputSourceID, 10) {
			continue
		}
		var source repo.Source
		for _, candidate := range sources {
			if strconv.FormatInt(candidate.ID, 10) == declared.ID {
				source = candidate
				break
			}
		}
		if !deferredMQTTSourceResourcesCandidate(source, declared, snapshots[i].DeclaredResources) {
			return nil
		}
		for alias, binding := range aliases {
			if reflect.DeepEqual(binding, declared) && streamexec.StatelessDeferredMQTTProgram(description.code, map[string]bool{alias: true}) {
				if resultDescription != nil {
					*resultDescription = description
				}
				return map[string]streamexec.ProgramSource{alias: binding}
			}
		}
	}
	return nil
}

func deferredMQTTFrozenCandidate(version repo.StreamVersion, source repo.Source, frozen repo.StreamSourceSnapshot, declared streamexec.ProgramSource) bool {
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return false
	}
	snapshots, err := version.Sources()
	if err != nil || len(manifest.Sources) != len(snapshots) {
		return false
	}
	matched := false
	for i, item := range manifest.Sources {
		if reflect.DeepEqual(item, declared) && reflect.DeepEqual(snapshots[i], frozen) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	if frozen.SourceID != source.ID || frozen.ConfigRevision <= 0 || source.ConfigRevision != frozen.ConfigRevision ||
		declared.ID != strconv.FormatInt(source.ID, 10) || frozen.Alias != declared.Key() ||
		!slices.Equal(frozen.Resources, declared.Resources) || len(declared.Resources) == 0 ||
		version.ValidateProgramExecutionSource(source) != nil {
		return false
	}
	return deferredMQTTSourceResourcesCandidate(source, declared, frozen.DeclaredResources)
}

func deferredMQTTSourceResourcesCandidate(source repo.Source, declared streamexec.ProgramSource, frozenDeclared []string) bool {
	var def SourceDefinition
	var resources []NativeResource
	if json.Unmarshal([]byte(source.Document), &def) != nil || source.DecodeProgramResources(&resources) != nil {
		return false
	}
	for _, ref := range declared.Resources {
		if deferredMQTTResolveResource(source, def, resources, ref, frozenDeclared) == nil {
			return false
		}
	}
	return true
}

func deferredMQTTResolveResource(source repo.Source, def SourceDefinition, resources []NativeResource, ref string, frozenDeclared []string) *NativeResource {
	found := false
	for i := range resources {
		if resources[i].ID == ref {
			found = true
			if deferredMQTTSourceCandidate(source, def, resources[i]) {
				return &resources[i]
			}
		}
	}
	if found {
		return nil
	}
	topic, ok := strings.CutPrefix(ref, "mqtt:")
	if !ok || !slices.Contains(frozenDeclared, ref) || def.MQTT == nil || !slices.Contains(def.MQTT.PublishTopics, topic) {
		return nil
	}
	resource := synthesizedDirectResource(def, ref)
	if resource == nil || !deferredMQTTSourceCandidate(source, def, *resource) {
		return nil
	}
	return resource
}

func deferredMQTTSourceCandidate(source repo.Source, def SourceDefinition, resource NativeResource) bool {
	if source.ID <= 0 || source.Builtin != "" || source.Protocol != string(MQTT) || def.Protocol != MQTT ||
		def.SourceType != "" || def.LocalBroker || def.ConnectionRole() != ClientRole || def.MQTT == nil ||
		!def.MQTT.AsyncPublish || def.MQTT.QoS != 0 || def.MQTT.DeviceIdentity || def.MQTT.PayloadFormat == "sparkplug-b" || def.Validate() != nil {
		return false
	}
	topic, ok := strings.CutPrefix(resource.ID, "mqtt:")
	return ok && validMQTTTopic(topic, false) && slices.Contains(programV2NativeActions(def, &resource), "source.publish")
}
