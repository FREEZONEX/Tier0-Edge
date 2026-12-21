package fleetv2

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

// Binding validation runs only for a configuration change. Sample evaluation
// uses the approved immutable binding and performs no data or metadata reads.
func validateAlarmBinding(ctx context.Context, rule *collectionalarm.Rule) error {
	binding := &rule.Binding
	sources := repo.NewSourceStreamRepo(ctx)
	if rule.Kind == collectionalarm.KindSourceWatch {
		if *binding != (collectionalarm.Binding{SourceID: binding.SourceID}) {
			return ErrInvalid
		}
		_, err := sources.Source(ctx, binding.SourceID)
		return err
	}
	if binding.StreamID <= 0 || binding.VersionID <= 0 || binding.EntryID == "" {
		return ErrInvalid
	}
	stream, err := sources.Stream(ctx, binding.StreamID)
	if err != nil {
		return err
	}
	if stream.ActiveVersion != binding.VersionID {
		return repo.ErrConflict
	}
	version, err := sources.Version(ctx, binding.StreamID, binding.VersionID)
	if err != nil {
		return err
	}
	if version.ActivatedAt <= 0 {
		return repo.ErrConflict
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return err
	}
	index := slices.IndexFunc(manifest.Entries, func(entry streamexec.ProgramEntry) bool { return entry.ID == binding.EntryID })
	if index < 0 {
		return ErrInvalid
	}
	entry := manifest.Entries[index]
	if rule.Kind == collectionalarm.KindMissing && (binding.Field == "" || entry.Kind != "interval" ||
		entry.IntervalMs <= 0 || rule.ExpectedIntervalMS != int64(entry.IntervalMs)) {
		return ErrInvalid
	}
	periodicSource := rule.Kind == collectionalarm.KindMissing && binding.SourceID != 0
	if periodicSource {
		// The Source is an explicit dependency for missing data, not a
		// protocol point attributed to this Sample by the timer.
		id := strconv.FormatInt(binding.SourceID, 10)
		if binding.ResourceRef != "" || !slices.ContainsFunc(manifest.Sources, func(source streamexec.ProgramSource) bool { return source.ID == id }) {
			return ErrInvalid
		}
		frozen, err := version.Sources()
		if err != nil {
			return err
		}
		selected := slices.IndexFunc(frozen, func(source repo.StreamSourceSnapshot) bool { return source.SourceID == binding.SourceID })
		if selected < 0 {
			return ErrInvalid
		}
		source, err := sources.Source(ctx, binding.SourceID)
		if err != nil {
			return err
		}
		if source.ConfigRevision != frozen[selected].ConfigRevision {
			return repo.ErrConflict
		}
		var definition sourcestream.SourceDefinition
		if json.Unmarshal([]byte(source.Document), &definition) != nil || string(definition.Protocol) != source.Protocol ||
			!sourcestream.SupportsPeriodicSourceAlarm(definition.Protocol) || definition.ConnectionRole() != sourcestream.ClientRole {
			return ErrInvalid
		}
	} else if binding.SourceID != 0 && entry.SourceID != strconv.FormatInt(binding.SourceID, 10) {
		return ErrInvalid
	}
	if binding.ResourceRef != "" && !slices.Contains(entry.ResourceRefs, binding.ResourceRef) {
		return ErrInvalid
	}
	binding.Generation = ""
	bindings, err := sources.ActiveStreamRolloutBindings(ctx)
	if err != nil {
		return err
	}
	release := bindings[binding.StreamID]
	if release.VersionID == binding.VersionID && release.EntryID == binding.EntryID {
		binding.Generation = release.Identity
	}
	if rule.Kind == collectionalarm.KindStreamExecution || rule.Kind == collectionalarm.KindStreamWrite {
		if binding.CollectionID != "" || binding.RecordID != "" || binding.Field != "" || binding.Unit != "" {
			return ErrInvalid
		}
		return nil
	}
	if alarmCadenceFromEntry(rule.Kind) {
		rule.ExpectedIntervalMS = 0
		if entry.Kind == "interval" {
			rule.ExpectedIntervalMS = int64(entry.IntervalMs)
		} else if rule.Kind == collectionalarm.KindFlat || rule.Kind == collectionalarm.KindFrequency {
			rule.ExpectedIntervalMS = sourcestream.PublishedOPCUAPollIntervalMS(version.Document, entry)
		}
	}
	if rule.Enabled && rule.ExpectedIntervalMS <= 0 &&
		(rule.Kind == collectionalarm.KindFlat || rule.Kind == collectionalarm.KindFrequency) {
		return ErrInvalid
	}
	if binding.CollectionID == "" || binding.RecordID == "" {
		return ErrInvalid
	}
	// The frozen rollout explicitly maps this protocol point to this output.
	// An entry's general list of inputs is insufficient to prove field mapping.
	mapped := binding.Generation != "" && release.CollectionID == binding.CollectionID &&
		release.RecordID == binding.RecordID && (binding.Field == "" || release.SampleField == binding.Field)
	if mapped {
		binding.SourceID, binding.ResourceRef = release.SourceID, release.ResourceRef
	} else if !periodicSource {
		binding.SourceID, binding.ResourceRef = 0, ""
	}
	meta := repo.NewUnsMetaRepo(ctx)
	outputs, err := version.ProgramV2Bindings()
	if err != nil {
		return err
	}
	found := slices.ContainsFunc(outputs, func(output repo.ProgramUNSBinding) bool {
		return output.CollectionID == binding.CollectionID && output.Reference.Writable() && output.Reference.Location != "cloud"
	})
	if !found {
		return ErrInvalid
	}
	collection, err := meta.Get(ctx, binding.CollectionID, false, "collection")
	if err != nil {
		return err
	}
	record, err := meta.Record(ctx, binding.CollectionID, binding.RecordID)
	if err != nil {
		return err
	}
	var document unsmeta.Document
	if err := json.Unmarshal(collection.Data, &document); err != nil {
		return err
	}
	schema, err := document.RecordSampleSchema(record.Data)
	if err != nil {
		return err
	}
	if schema == nil || schema.Type != "object" {
		return ErrInvalid
	}
	binding.Unit = ""
	if binding.Field != "" {
		field, ok := schema.Properties[binding.Field]
		if !ok || !alarmFieldAccepts(*rule, field) {
			return ErrInvalid
		}
		binding.Unit = field.Unit
	}
	return nil
}

func alarmCadenceFromEntry(kind string) bool {
	switch kind {
	case collectionalarm.KindState, collectionalarm.KindRate, collectionalarm.KindFlat, collectionalarm.KindFrequency:
		return true
	default:
		return false
	}
}

func alarmFieldAccepts(rule collectionalarm.Rule, field unsmeta.Schema) bool {
	switch rule.Kind {
	case collectionalarm.KindThreshold, collectionalarm.KindRate:
		return field.Type == "number" || field.Type == "integer"
	case collectionalarm.KindFlat:
		return field.Type == "number" || field.Type == "integer" || field.Type == "boolean" || field.Type == "string"
	case collectionalarm.KindState:
		if field.Type != "boolean" && field.Type != "integer" && field.Type != "string" {
			return false
		}
		if len(rule.StateValue) == 0 {
			return !rule.Enabled
		}
		value, err := collectionalarm.DecodeStateValue(rule.StateValue)
		return err == nil && field.Accepts(value)
	default:
		return true
	}
}
