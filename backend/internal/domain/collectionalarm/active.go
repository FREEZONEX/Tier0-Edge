package collectionalarm

import "maps"

type activeEntry struct {
	stream int64
	entry  string
}

type activeStreams struct {
	entries map[activeEntry]Binding
	streams map[int64][]Binding
	sources map[int64]bool
}

// SetActiveStreams publishes the already loaded watch plans. It never loads a
// plan or takes the evaluation lock. An empty snapshot suspends every rule
// whose object requires an active Stream.
func (s *Service) SetActiveStreams(bindings []Binding) {
	if s == nil {
		return
	}
	previous := s.active.Load()
	if previous != nil && previous.samePlans(bindings) {
		return
	}
	active := &activeStreams{
		entries: make(map[activeEntry]Binding, len(bindings)),
		streams: make(map[int64][]Binding), sources: make(map[int64]bool),
	}
	for _, binding := range bindings {
		if binding.StreamID <= 0 || binding.VersionID <= 0 {
			continue
		}
		item := activePlan(binding)
		active.entries[activeEntry{item.StreamID, item.EntryID}] = item
	}
	if previous != nil && maps.Equal(active.entries, previous.entries) {
		return
	}
	for _, entry := range active.entries {
		active.streams[entry.StreamID] = append(active.streams[entry.StreamID], entry)
		if entry.SourceID > 0 {
			active.sources[entry.SourceID] = true
		}
	}
	s.active.Store(active)
}

// The authoritative planner returns one descriptor per stream entry.
func (a *activeStreams) samePlans(bindings []Binding) bool {
	if len(a.entries) != len(bindings) {
		return false
	}
	for _, binding := range bindings {
		plan, exists := a.entries[activeEntry{binding.StreamID, binding.EntryID}]
		if !exists || plan != activePlan(binding) {
			return false
		}
	}
	return true
}

func activePlan(binding Binding) Binding {
	return Binding{StreamID: binding.StreamID, VersionID: binding.VersionID,
		EntryID: binding.EntryID, Generation: binding.Generation, SourceID: binding.SourceID}
}

func (a *activeStreams) permits(binding Binding, observation bool) bool {
	if a == nil {
		return true
	}
	if binding.StreamID == 0 {
		return binding.SourceID > 0 && a.sources[binding.SourceID]
	}
	if binding.EntryID != "" {
		active, exists := a.entries[activeEntry{binding.StreamID, binding.EntryID}]
		return exists && matchesActive(active, binding, observation)
	}
	for _, active := range a.streams[binding.StreamID] {
		if matchesActive(active, binding, observation) {
			return true
		}
	}
	return false
}

func matchesActive(active, binding Binding, observation bool) bool {
	if binding.SourceID > 0 && active.SourceID > 0 && binding.SourceID != active.SourceID {
		return false
	}
	if observation {
		return active.VersionID == binding.VersionID && active.Generation == binding.Generation
	}
	return (binding.VersionID == 0 || active.VersionID == binding.VersionID) &&
		(binding.Generation == "" || active.Generation == binding.Generation)
}

func (a *activeStreams) unchanged(previous *activeStreams, binding Binding) bool {
	if a == previous {
		return true
	}
	if a == nil || previous == nil {
		return false
	}
	if binding.StreamID == 0 {
		return a.sources[binding.SourceID] == previous.sources[binding.SourceID]
	}
	if binding.EntryID != "" {
		key := activeEntry{binding.StreamID, binding.EntryID}
		return a.entries[key] == previous.entries[key]
	}
	if len(a.streams[binding.StreamID]) != len(previous.streams[binding.StreamID]) {
		return false
	}
	for _, item := range a.streams[binding.StreamID] {
		if previous.entries[activeEntry{item.StreamID, item.EntryID}] != item {
			return false
		}
	}
	return true
}

func periodicDependency(rule Rule) bool {
	return rule.Kind == KindMissing && rule.Binding.SourceID > 0 && rule.Binding.ResourceRef == ""
}

func (i *ruleIndex) periodicActive(active *activeStreams, source int64) bool {
	for _, rule := range i.periodic[source] {
		if active.permits(rule.Binding, false) {
			return true
		}
	}
	return false
}

func (i *ruleIndex) permitsRule(active *activeStreams, rule *compiledRule) bool {
	if rule.Kind == KindSourceWatch {
		source := rule.Binding.SourceID
		if i.periodicActive(active, source) {
			return true
		}
		if i.automatic[rule.ID] != nil {
			return false
		}
	}
	return active.permits(rule.Binding, false)
}
