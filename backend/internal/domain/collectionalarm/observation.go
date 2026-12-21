package collectionalarm

import (
	"encoding/json"
	"strings"
	"time"
)

type observation struct {
	rule         *compiledRule
	at           time.Time
	quality      string
	value        float64
	present      bool
	numeric      bool
	protocol     bool
	failed       bool
	repeatedTime bool
	stateKind    stateType
	identity     string
	detail       string // Runtime reason or the text retained for a state sample.
	interest     uint64
}

type watchObservation struct {
	sourceID   int64
	at         time.Time
	validAfter time.Time
	ready      bool
	fault      bool  // An observed subscription failure, without a confirmed reconnect.
	receiptMS  int64 // Receipt timestamp shared with the timer's committed Sample.
	entry      activeEntry
}

type observationBatch struct {
	binding      Binding
	items        []observation
	watch        watchObservation
	periodic     bool
	loss         uint64
	sampleTimeMS int64
}

func (s *Service) WatchesSample(binding Binding) bool {
	return s.watchesSample(binding, false)
}

// WatchesStaleSample checks interest in a successful write with an unchanged Sample time.
func (s *Service) WatchesStaleSample(binding Binding) bool {
	return s.watchesSample(binding, true)
}

func (s *Service) watchesSample(binding Binding, staleOnly bool) bool {
	if s == nil || !s.active.Load().permits(binding, true) {
		return false
	}
	index := s.index.Load()
	fields := index.samples[sampleKey{binding.StreamID, binding.CollectionID, binding.RecordID}]
	for field, rules := range fields {
		if binding.Field != "" && field != "" && binding.Field != field {
			continue
		}
		for _, rule := range rules {
			if (!staleOnly || rule.Kind == KindStale) && matches(rule.Binding, binding, false) {
				return true
			}
		}
	}
	return false
}

func (s *Service) ReportGap() {
	if s != nil {
		s.dropped.Add(1)
	}
}

func (s *Service) ObserveSample(binding Binding, values map[string]any, quality string, at time.Time) {
	s.ObserveTimedSample(binding, values, quality, at, 0)
}

// ObserveTimedSample projects matching committed values with their sample and receipt times.
func (s *Service) ObserveTimedSample(binding Binding, values map[string]any, quality string, at time.Time, sampleTimeMS int64) {
	s.observeTimedSample(binding, values, quality, at, sampleTimeMS, false)
}

// ObserveRepeatedSampleTime accepts age evidence when a committed run's
// validated output reused a Sample key. It cannot establish a fresh baseline.
func (s *Service) ObserveRepeatedSampleTime(binding Binding, values map[string]any, quality string, at time.Time, sampleTimeMS int64) {
	s.observeTimedSample(binding, values, quality, at, sampleTimeMS, true)
}

func (s *Service) observeTimedSample(binding Binding, values map[string]any, quality string, at time.Time, sampleTimeMS int64, repeatedTime bool) {
	if s == nil || at.IsZero() || !s.active.Load().permits(binding, true) {
		return
	}
	index := s.index.Load()
	fields := index.samples[sampleKey{binding.StreamID, binding.CollectionID, binding.RecordID}]
	if len(fields) == 0 {
		return
	}
	batch := observationBatch{binding: binding, loss: s.dropped.Load(), sampleTimeMS: sampleTimeMS}
	// The Sample contract treats an omitted quality as ordinary validated data.
	if strings.TrimSpace(quality) == "" {
		quality = "Good"
	} else {
		quality = observationQuality(quality)
	}
	good := goodQuality(quality)
	if repeatedTime && !good {
		return
	}
	for field, rules := range fields {
		if binding.Field != "" && field != "" && binding.Field != field {
			continue
		}
		raw, present := values[field]
		if repeatedTime && (!present || raw == nil) {
			continue
		}
		var state stateScalar
		var value float64
		var numeric, projectedNumber, projectedState bool
		for _, rule := range rules {
			// An omitted field in a good, partial Sample says nothing about
			// that field's current value or freshness.
			if repeatedTime && rule.Kind != KindStale || !matches(rule.Binding, binding, false) ||
				!present && good && (rule.Kind != KindQuality || field != "") {
				continue
			}
			input := observation{
				rule: rule, at: at, quality: quality, present: present && raw != nil, repeatedTime: repeatedTime,
			}
			switch rule.Kind {
			case KindThreshold, KindRate:
				if good && !projectedNumber {
					value, numeric = number(raw)
					projectedNumber = true
				}
				input.value, input.numeric = value, numeric
			case KindState:
				if good && !projectedState {
					state = sampleState(raw)
					projectedState = true
				}
				input.stateKind, input.detail = state.kind, state.text
				input.value = float64(state.integer) // A validated safe integer is exact.
			case KindFlat:
				if good && input.present {
					input.projectFlatValue(raw)
				}
			}
			batch.items = append(batch.items, input)
		}
	}
	s.offer(batch)
}

// ObserveQuality uses only the existing bound protocol observation. A good
// protocol status alone cannot produce a successful Sample or a numeric value.
func (s *Service) ObserveQuality(binding Binding, quality string, at time.Time) {
	if s == nil || at.IsZero() || !s.active.Load().permits(binding, true) {
		return
	}
	index := s.index.Load()
	rules := index.sourceQuality[sourceKey{binding.SourceID, binding.ResourceRef}]
	if len(rules) == 0 {
		return
	}
	quality = observationQuality(quality)
	batch := observationBatch{binding: binding, loss: s.dropped.Load()}
	for _, rule := range rules {
		if matches(rule.Binding, binding, true) && (rule.Kind == KindQuality || !goodQuality(quality)) {
			batch.items = append(batch.items, observation{rule: rule, at: at, quality: quality, protocol: true})
		}
	}
	s.offer(batch)
}

// WantsRuntimeSuccess lets post-commit hooks skip staging a successful
// outcome until a failure candidate or active instance needs recovery evidence.
func (s *Service) WantsRuntimeSuccess(kind string, binding Binding) bool {
	if s == nil || !isRuntime(kind) || !s.active.Load().permits(binding, true) {
		return false
	}
	id := binding.StreamID
	if kind == KindSourceWatch {
		id = binding.SourceID
	}
	for _, rule := range s.index.Load().runtime[runtimeKey{kind, id}] {
		if rule.runtimeInterest.Load() != 0 && matches(rule.Binding, binding, false) {
			return true
		}
	}
	return false
}

// HasPeriodicRules lets the host skip scanning the entry manifest until a
// Source-backed interval rule is configured.
func (s *Service) HasPeriodicRules() bool {
	return s != nil && len(s.index.Load().periodic) != 0
}

// WatchesPeriodicSource is a lock-free check over existing rules and plans.
func (s *Service) WatchesPeriodicSource(source int64, entry Binding) bool {
	if s == nil {
		return false
	}
	active := s.active.Load()
	return active.permits(entry, true) && s.index.Load().periodicActive(active, source)
}

// ObservePeriodicSource receives a device read result from an admitted timer.
// Resource and script errors are not Source connectivity evidence.
func (s *Service) ObservePeriodicSource(source int64, entry Binding, failed bool, at time.Time, receiptMS int64) {
	if at.IsZero() || !s.WatchesPeriodicSource(source, entry) {
		return
	}
	batch := observationBatch{binding: entry, periodic: true, loss: s.dropped.Load(),
		watch: watchObservation{sourceID: source, at: at, ready: !failed, receiptMS: receiptMS,
			entry: activeEntry{entry.StreamID, entry.EntryID}}}
	s.offer(batch)
}

func (s *Service) ObserveRuntime(kind string, binding Binding, failed bool, identity, reason string, at time.Time) {
	if s == nil || at.IsZero() || !isRuntime(kind) {
		return
	}
	active := s.active.Load()
	if !active.permits(binding, true) {
		return
	}
	index := s.index.Load()
	id := binding.StreamID
	batch := observationBatch{binding: binding, loss: s.dropped.Load()}
	if kind == KindSourceWatch {
		id = binding.SourceID
		lost := failed && reason == "watchObservationLost"
		if index.watchSources[id] {
			batch.watch = watchObservation{sourceID: id, at: at, ready: !failed, fault: failed && !lost}
		}
		if lost || index.periodicActive(active, id) {
			// The worker groups subscription and interval evidence for explicit
			// Source rules, while tracking their ability to recover separately.
			s.offer(batch)
			return
		}
	}
	for _, rule := range index.runtime[runtimeKey{kind, id}] {
		if !matches(rule.Binding, binding, false) {
			continue
		}
		interest := rule.runtimeInterest.Load()
		if failed {
			interest = rule.runtimeInterest.Add(1)
		}
		if interest != 0 {
			batch.items = append(batch.items, observation{
				rule: rule, at: at, failed: failed, identity: identity, detail: reason, interest: interest,
			})
		}
	}
	s.offer(batch)
}

func (s *Service) offer(batch observationBatch) {
	if len(batch.items) == 0 && batch.watch.sourceID == 0 {
		return
	}
	select {
	case s.queue <- batch:
	default:
		s.ReportGap()
	}
}

func matches(rule, observed Binding, protocol bool) bool {
	if protocol {
		return (observed.StreamID == 0 || rule.StreamID == 0 || observed.StreamID == rule.StreamID) &&
			(observed.VersionID == 0 || rule.VersionID == 0 || observed.VersionID == rule.VersionID) &&
			(observed.Generation == "" || rule.Generation == "" || observed.Generation == rule.Generation) &&
			(observed.EntryID == "" || rule.EntryID == "" || observed.EntryID == rule.EntryID)
	}
	return (rule.SourceID == 0 || observed.SourceID == 0 || rule.SourceID == observed.SourceID) &&
		(rule.VersionID == 0 || rule.VersionID == observed.VersionID) &&
		(rule.Generation == "" || rule.Generation == observed.Generation) &&
		(rule.EntryID == "" || rule.EntryID == observed.EntryID) &&
		(rule.ResourceRef == "" || observed.ResourceRef == "" || rule.ResourceRef == observed.ResourceRef)
}

func isRuntime(kind string) bool {
	return kind == KindSourceWatch || kind == KindStreamExecution || kind == KindStreamWrite
}

func observationQuality(quality string) string {
	if strings.EqualFold(quality, "BadCommunicationError") || !validText(quality, maxReasonLen, true) {
		return ""
	}
	return quality
}

func goodQuality(quality string) bool {
	return len(quality) >= 4 && strings.EqualFold(quality[:4], "Good")
}

func badQuality(quality string) bool {
	return len(quality) >= 3 && strings.EqualFold(quality[:3], "Bad")
}

func number(raw any) (float64, bool) {
	var value float64
	switch n := raw.(type) {
	case float64:
		value = n
	case float32:
		value = float64(n)
	case int:
		value = float64(n)
	case int64:
		value = float64(n)
	case int32:
		value = float64(n)
	case uint64:
		value = float64(n)
	case uint:
		value = float64(n)
	case json.Number:
		var err error
		value, err = n.Float64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	return value, finite(value)
}
