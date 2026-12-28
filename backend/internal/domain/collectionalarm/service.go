package collectionalarm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

const (
	queueCapacity  = 256
	evaluationTick = 250 * time.Millisecond
)

type Service struct {
	directory                         string
	diskEvents                        bool
	standalone                        bool
	mu                                sync.Mutex
	durable                           localState
	index                             atomic.Pointer[ruleIndex]
	active                            atomic.Pointer[activeStreams]
	dropped                           atomic.Uint64
	queue                             chan observationBatch
	deliveryReady, localDeliveryReady chan struct{}
	start                             sync.Once

	// These are owned by the evaluation worker while holding mu. They are
	// deliberately reconstructed after restart instead of treating stale
	// sample history as proof of continuous observations.
	candidates      map[string]*candidate
	watches         map[int64]watchObservation
	periodicWatches map[int64]watchObservation
	observedDrop    uint64
	activeSeen      *activeStreams
	lastError       time.Time
}

type compiledRule struct {
	Rule
	appliedAt       int64
	stateValue      stateScalar
	runtimeInterest atomic.Uint64
}

type sampleKey struct {
	stream     int64
	collection string
	record     string
}

type sourceKey struct {
	source   int64
	resource string
}

type runtimeKey struct {
	kind string
	id   int64
}

type ruleIndex struct {
	samples       map[sampleKey]map[string][]*compiledRule
	sourceQuality map[sourceKey][]*compiledRule
	runtime       map[runtimeKey][]*compiledRule
	streams       map[int64]bool
	watchSources  map[int64]bool
	periodic      map[int64][]*compiledRule
	automatic     map[string]*compiledRule
	rules         map[string]*compiledRule
}

// Open stores rules and the event buffer in a single directory.
func Open(directory string) (*Service, error) {
	if directory == "" {
		return nil, ErrInvalid
	}
	return OpenWithEventDirectory(directory, directory)
}

// OpenWithEventDirectory uses a memory event buffer unless a separate
// directory is explicitly configured. In disk mode both the rule snapshot
// and event buffer live together on the configured volume for atomic updates.
func OpenWithEventDirectory(rulesDirectory, eventDirectory string) (*Service, error) {
	directory := rulesDirectory
	if eventDirectory != "" {
		directory = eventDirectory
	}
	if directory == "" {
		return nil, ErrInvalid
	}
	state, err := readState(directory)
	if err != nil {
		return nil, err
	}
	if eventDirectory == "" {
		clear(state.Active)
		state.Pending = nil
		state.LocalPending = nil
	}
	service := &Service{
		directory: directory, diskEvents: eventDirectory != "", durable: state,
		queue:         make(chan observationBatch, queueCapacity),
		deliveryReady: make(chan struct{}, 1), localDeliveryReady: make(chan struct{}, 1),
		candidates: make(map[string]*candidate), watches: make(map[int64]watchObservation),
		periodicWatches: make(map[int64]watchObservation),
	}
	service.rebuildIndex()
	return service, nil
}

func (s *Service) Start(ctx context.Context) {
	s.start.Do(func() { go s.run(ctx) })
}

func (s *Service) Rules() []Rule {
	s.mu.Lock()
	defer s.mu.Unlock()
	rules := make([]Rule, 0, len(s.durable.Rules))
	for _, rule := range s.durable.Rules {
		rules = append(rules, copyRule(rule))
	}
	slices.SortFunc(rules, func(a, b Rule) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return rules
}

func (s *Service) Rule(id string) (Rule, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rule, ok := s.durable.Rules[id]
	return copyRule(rule), ok
}

// StaleRuleIDs reports configured rules whose bindings are suspended by the
// latest active Source and Stream snapshot.
func (s *Service) StaleRuleIDs() []string {
	active, index := s.active.Load(), s.index.Load()
	stale := make([]string, 0)
	for id, rule := range index.rules {
		if index.automatic[id] == nil && !index.permitsRule(active, rule) {
			stale = append(stale, id)
		}
	}
	slices.Sort(stale)
	return stale
}

func generatedRuleID(kind string, binding Binding) string {
	// Binding contains only JSON scalars.
	binding.VersionID, binding.Generation, binding.Unit = 0, "", ""
	body, _ := json.Marshal(binding)
	hash := sha256.Sum256(append([]byte(kind+":"), body...))
	return "rule-" + hex.EncodeToString(hash[:16])
}

func (s *Service) Put(rule Rule, expectedRevision int64) (Rule, error) {
	return s.PutWithAudience(rule, expectedRevision, nil, false)
}

// A save from either directory preserves the choice made in the other directory.
func (s *Service) PutWithAudience(rule Rule, expectedRevision int64, key *string, fleet bool) (Rule, error) {
	if key != nil && !validAudience(*key) {
		return Rule{}, ErrInvalid
	}
	if expectedRevision < 0 || rule.Validate() != nil {
		return Rule{}, ErrInvalid
	}
	rule.StateValue = decodeStateScalar(rule.StateValue).json()
	if rule.ID == "" {
		if expectedRevision != 0 {
			return Rule{}, ErrInvalid
		}
		binding := rule.Binding
		if periodicDependency(rule) {
			// A Source association belongs to the existing interval field rule.
			binding.SourceID = 0
		}
		rule.ID = generatedRuleID(rule.Kind, binding)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	previous, exists := s.durable.Rules[rule.ID]
	rule.LocalAudience, rule.FleetAudience = previous.LocalAudience, previous.FleetAudience
	if key != nil {
		if fleet {
			rule.FleetAudience = *key
		} else {
			rule.LocalAudience = *key
		}
	}
	streamID, sourceID := rule.Owner()
	previousStreamID, previousSourceID := previous.Owner()
	if exists && (streamID != previousStreamID || sourceID != previousSourceID) {
		return Rule{}, ErrConflict
	}
	rule.Revision = previous.Revision
	if exists && expectedRevision <= previous.Revision && rulesEqual(previous, rule) {
		return copyRule(previous), nil
	}
	if expectedRevision != previous.Revision {
		return Rule{}, ErrConflict
	}
	if !exists && len(s.durable.Rules) >= MaxRules {
		return Rule{}, ErrCapacity
	}
	previous.LocalAudience, previous.FleetAudience = rule.LocalAudience, rule.FleetAudience
	recipientsOnly := exists && rulesEqual(previous, rule)
	rule.Revision++
	rule = copyRule(rule)
	now := time.Now().UnixMilli()
	next := s.durable
	next.Rules = maps.Clone(next.Rules)
	next.Rules[rule.ID] = rule
	if recipientsOnly {
		if err := s.replaceState(next, true); err != nil {
			return Rule{}, err
		}
		s.rebuildIndex()
		return copyRule(rule), nil
	}
	if err := s.commitRules(next, map[string]Rule{rule.ID: rule}, now); err != nil {
		return Rule{}, err
	}
	return copyRule(rule), nil
}

// PutPointBatch writes one snapshot and publishes one index. A conflict or
// persistence error leaves the entire selection untouched. Revisions are the
// expected versions. New rules always have a server-derived identity.
func (s *Service) PutPointBatch(rules []Rule) error {
	if len(rules) == 0 || len(rules) > MaxRules {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.durable
	next.Rules = maps.Clone(next.Rules)
	changed := make(map[string]Rule, len(rules))
	for _, rule := range rules {
		if !rule.IsPoint() || (rule.Kind != KindThreshold && rule.Kind != KindState) || rule.Validate() != nil {
			return ErrInvalid
		}
		if rule.ID == "" {
			if rule.Revision != 0 {
				return ErrInvalid
			}
			rule.ID = generatedRuleID(rule.Kind, rule.Binding)
		} else if rule.Revision == 0 {
			return ErrInvalid
		}
		previous, exists := next.Rules[rule.ID]
		if previous.Revision != rule.Revision || (exists && (previous.Kind != rule.Kind || previous.Binding != rule.Binding)) {
			return ErrConflict
		}
		rule.LocalAudience, rule.FleetAudience = previous.LocalAudience, previous.FleetAudience
		rule.StateValue = decodeStateScalar(rule.StateValue).json()
		if exists && rulesEqual(previous, rule) {
			continue
		}
		rule.Revision++
		rule = copyRule(rule)
		next.Rules[rule.ID] = rule
		changed[rule.ID] = rule
	}
	if len(next.Rules) > MaxRules {
		return ErrCapacity
	}
	if len(changed) == 0 {
		return nil
	}
	return s.commitRules(next, changed, time.Now().UnixMilli())
}

// Caller holds mu. Only reset timers for rules whose conditions changed.
func (s *Service) commitRules(next localState, changed map[string]Rule, now int64) error {
	next.AppliedAt = maps.Clone(next.AppliedAt)
	for id := range changed {
		next.AppliedAt[id] = now
	}
	next.Active = maps.Clone(next.Active)
	next.Pending = slices.Clone(next.Pending)
	next.LocalPending = slices.Clone(next.LocalPending)
	for key, active := range s.durable.Active {
		rule, ok := changed[active.Rule.ID]
		if !ok {
			continue
		}
		previous := s.durable.Rules[rule.ID]
		reason := ""
		switch {
		case !rule.Enabled:
			if rule.Kind != KindSourceWatch || !s.index.Load().periodicActive(s.active.Load(), rule.Binding.SourceID) {
				reason = "ruleDisabled"
			}
		case previous.Kind != rule.Kind || previous.Binding != rule.Binding:
			reason = "ruleChanged"
		case isRemovedLimit(key, rule) || !bytes.Equal(previous.StateValue, rule.StateValue) || !equalLimit(previous.RateLimit, rule.RateLimit):
			reason = "ruleChanged"
		case (rule.Kind == KindStale || rule.Kind == KindFlat) && previous.DelayMS != rule.DelayMS:
			reason = "ruleChanged"
		case !equalLimit(previous.FrequencyTolerancePercent, rule.FrequencyTolerancePercent):
			reason = "ruleChanged"
		}
		if reason != "" {
			if err := s.addTransition(&next, key, active.Rule, StateResolved, reason, now, nil, nil); err != nil {
				return err
			}
		}
	}
	if err := s.replaceState(next, true); err != nil {
		return err
	}
	s.rebuildIndex()
	for id := range changed {
		for _, variant := range []string{"", "high", "low"} {
			delete(s.candidates, alarmKey(id, variant))
		}
		if compiled := s.index.Load().rules[id]; compiled != nil {
			s.armMissing(compiled, s.active.Load(), time.UnixMilli(now))
		}
	}
	return nil
}

func rulesEqual(a, b Rule) bool {
	return reflect.DeepEqual(a, b)
}

func equalLimit(a, b *float64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (s *Service) SetTarget(target string) error {
	if !validText(target, maxIdentifierLen, true) {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.durable.Target == target {
		return nil
	}
	next := s.durable
	next.Target = target
	// Events created before Fleet registration are local. The first known
	// destination adopts them. Already addressed events keep their direction.
	if target != "" {
		next.Pending = slices.Clone(next.Pending)
		for i, event := range next.Pending {
			if event.Target == "" {
				event.Target = target
				next.Pending[i] = event
			}
		}
		next.Active = maps.Clone(next.Active)
		for key, event := range next.Active {
			if event.Target == "" {
				event.Target = target
				next.Active[key] = event
			}
		}
	}
	return s.replaceState(next, true)
}

// ConfigureStandalone is called before starting the evaluator.
func (s *Service) ConfigureStandalone(standalone bool) { s.standalone = standalone }

func (s *Service) LocalPending(limit int) []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Event
	for _, event := range s.durable.LocalPending[:max(0, min(limit, len(s.durable.LocalPending)))] {
		out = append(out, copyEvent(event))
	}
	return out
}

func (s *Service) AcknowledgeLocal(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.durable
	if len(next.LocalPending) == 0 || next.LocalPending[0].ID != id {
		return ErrConflict
	}
	next.LocalPending = next.LocalPending[1:]
	return s.replaceState(next, false)
}

func (s *Service) HasPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.durable.Pending) > 0
}

func (s *Service) Pending(limit int) []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending(limit, "", false)
}

// PendingFor returns only events assigned to the authenticated Center.
func (s *Service) PendingFor(target string, limit int) []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending(limit, target, true)
}

func (s *Service) pending(limit int, target string, matchTarget bool) []Event {
	if limit <= 0 {
		return []Event{}
	}
	pending := make([]Event, 0, min(limit, len(s.durable.Pending)))
	for _, event := range s.durable.Pending {
		if !matchTarget || event.Target == target {
			pending = append(pending, copyEvent(event))
			if len(pending) == limit {
				break
			}
		}
	}
	return pending
}

func (s *Service) AcknowledgeEvents(ids []string) error {
	if len(ids) > maxPending {
		return ErrInvalid
	}
	if len(ids) == 0 {
		return nil
	}
	acknowledged := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !validText(id, maxIdentifierLen, false) {
			return ErrInvalid
		}
		acknowledged[id] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.durable
	next.Pending = make([]Event, 0, len(s.durable.Pending))
	for _, event := range s.durable.Pending {
		if !acknowledged[event.ID] {
			next.Pending = append(next.Pending, event)
		}
	}
	if len(next.Pending) == len(s.durable.Pending) {
		return nil
	}
	return s.replaceState(next, false)
}

func (s *Service) DeliveryReady() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.deliveryReady
}
func (s *Service) LocalDeliveryReady() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.localDeliveryReady
}

func (s *Service) replaceState(state localState, configurationChanged bool) error {
	if s.diskEvents || configurationChanged {
		snapshot := state
		if !s.diskEvents {
			snapshot.Active = map[string]Event{}
			snapshot.Pending = nil
			snapshot.LocalPending = nil
			snapshot.Sequence = 0
		}
		if err := writeState(s.directory, snapshot); err != nil {
			return err
		}
	}
	prior := s.durable
	s.durable = state
	if len(state.Pending) > len(prior.Pending) || len(state.Pending) > 0 && state.Target != prior.Target {
		select {
		case s.deliveryReady <- struct{}{}:
		default:
		}
	}
	if len(state.LocalPending) > len(prior.LocalPending) {
		select {
		case s.localDeliveryReady <- struct{}{}:
		default:
		}
	}
	return nil
}

func (s *Service) addTransition(state *localState, key string, rule Rule, phase, reason string, at int64, value *float64, observedState json.RawMessage) error {
	if state.Sequence == ^uint64(0) {
		return ErrCapacity
	}
	open := state.Active[key]
	if (phase == StateOpen && open.ID != "") || (phase == StateResolved && open.ID == "") {
		return nil
	}
	if !validText(reason, maxReasonLen, true) {
		reason = "observation"
	}
	id := uuid.NewString()
	event := Event{
		ID: id, InstanceID: id, Target: state.Target, Rule: rule, State: phase,
		Reason: reason, OccurredAt: at, Value: value, ObservedState: observedState, Sequence: state.Sequence + 1,
	}
	if phase == StateResolved {
		event.InstanceID, event.Target, event.Rule = open.InstanceID, open.Target, open.Rule
	}
	if err := event.Validate(); err != nil {
		return err
	}
	local := event.Rule.IsPoint()
	// Previously unaddressed events keep their Fleet adoption behavior. A
	// standalone, explicitly local notification has its own delivery receipt.
	forward := !s.standalone || event.Rule.LocalAudience == "" || event.Target != ""
	if forward && len(state.Pending) >= maxPending || local && len(state.LocalPending) >= maxPending {
		return ErrCapacity
	}
	if forward {
		state.Pending = append(state.Pending, event)
	}
	if local {
		state.LocalPending = append(state.LocalPending, event)
	}
	state.Sequence = event.Sequence
	if phase == StateOpen {
		state.Active[key] = event
	} else {
		delete(state.Active, key)
	}
	return nil
}

func (s *Service) rebuildIndex() {
	old := s.index.Load()
	index := &ruleIndex{
		samples: make(map[sampleKey]map[string][]*compiledRule), sourceQuality: make(map[sourceKey][]*compiledRule),
		runtime: make(map[runtimeKey][]*compiledRule), streams: make(map[int64]bool),
		watchSources: make(map[int64]bool), rules: make(map[string]*compiledRule),
		periodic: make(map[int64][]*compiledRule), automatic: make(map[string]*compiledRule),
	}
	for _, rule := range s.durable.Rules {
		if !rule.Enabled {
			continue
		}
		compiled := &compiledRule{Rule: rule, appliedAt: s.durable.AppliedAt[rule.ID], stateValue: decodeStateScalar(rule.StateValue)}
		if old != nil {
			if previous := old.rules[rule.ID]; previous != nil &&
				old.automatic[rule.ID] == nil && previous.Revision == rule.Revision {
				compiled = previous
			}
		}
		if s.durable.Active[alarmKey(rule.ID, "")].ID != "" && isRuntime(rule.Kind) {
			compiled.runtimeInterest.CompareAndSwap(0, 1)
		}
		index.rules[rule.ID] = compiled
		b := rule.Binding
		if b.StreamID > 0 {
			index.streams[b.StreamID] = true
		}
		if b.SourceID > 0 {
			index.watchSources[b.SourceID] = true
		}
		if periodicDependency(rule) {
			index.periodic[b.SourceID] = append(index.periodic[b.SourceID], compiled)
		}
		switch rule.Kind {
		case KindMissing, KindQuality, KindThreshold, KindState, KindRate, KindStale, KindFlat, KindFrequency:
			if b.CollectionID != "" && b.RecordID != "" {
				key := sampleKey{b.StreamID, b.CollectionID, b.RecordID}
				if index.samples[key] == nil {
					index.samples[key] = make(map[string][]*compiledRule)
				}
				index.samples[key][b.Field] = append(index.samples[key][b.Field], compiled)
			}
			if b.SourceID > 0 && b.ResourceRef != "" && !isDataQuality(rule.Kind) {
				key := sourceKey{b.SourceID, b.ResourceRef}
				index.sourceQuality[key] = append(index.sourceQuality[key], compiled)
			}
		default:
			id := b.StreamID
			if rule.Kind == KindSourceWatch {
				id = b.SourceID
			}
			key := runtimeKey{rule.Kind, id}
			index.runtime[key] = append(index.runtime[key], compiled)
		}
	}
	for _, event := range s.durable.Active {
		source, id := event.Rule.Binding.SourceID, event.Rule.ID
		if event.Rule.Kind == KindSourceWatch && len(index.periodic[source]) != 0 && index.rules[id] == nil {
			// An already open incident retains its identity if the Source's
			// explicit rule was added or disabled while the device was down.
			index.addAutomaticSource(old, source, id, true)
		}
	}
	for source := range index.periodic {
		key := runtimeKey{KindSourceWatch, source}
		if len(index.runtime[key]) > 0 {
			slices.SortFunc(index.runtime[key], func(a, b *compiledRule) int {
				if (index.automatic[a.ID] != nil) != (index.automatic[b.ID] != nil) {
					if index.automatic[a.ID] == nil {
						return -1
					}
					return 1
				}
				return strings.Compare(a.ID, b.ID)
			})
			continue
		}
		binding := Binding{SourceID: source}
		index.addAutomaticSource(old, source, generatedRuleID(KindSourceWatch, binding), false)
	}
	s.index.Store(index)
	active := s.active.Load()
	for source := range s.periodicWatches {
		if !index.periodicActive(active, source) {
			delete(s.periodicWatches, source)
		}
	}
}

func (i *ruleIndex) addAutomaticSource(old *ruleIndex, source int64, id string, open bool) {
	compiled := &compiledRule{Rule: Rule{ID: id, Revision: 1, Kind: KindSourceWatch,
		Enabled: true, Severity: SeverityWarning, Binding: Binding{SourceID: source}}}
	if old != nil && old.automatic[id] != nil {
		compiled = old.automatic[id]
	}
	if open {
		compiled.runtimeInterest.CompareAndSwap(0, 1)
	}
	i.rules[id], i.automatic[id] = compiled, compiled
	key := runtimeKey{KindSourceWatch, source}
	i.runtime[key] = append(i.runtime[key], compiled)
}

// HasRules reports whether any rule is enabled using the immutable index.
func (s *Service) HasRules() bool {
	if s == nil {
		return false
	}
	index := s.index.Load()
	return index != nil && len(index.rules) != 0
}

func (s *Service) WatchesStream(id int64) bool {
	if s == nil {
		return false
	}
	index := s.index.Load()
	return index != nil && index.streams[id]
}

func (s *Service) WatchesSource(id int64) bool {
	if s == nil {
		return false
	}
	index := s.index.Load()
	return index != nil && index.watchSources[id]
}

func (s *Service) Dropped() uint64 { return s.dropped.Load() }

func (s *Service) run(ctx context.Context) {
	ticker := time.NewTicker(evaluationTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case batch := <-s.queue:
			s.evaluate(batch, time.Now())
		case now := <-ticker.C:
			s.evaluate(observationBatch{}, now)
		}
	}
}

func (s *Service) reportPersistenceError(err error, now time.Time) {
	if err != nil && now.Sub(s.lastError) >= time.Minute {
		s.lastError = now
		logx.Error(fmt.Errorf("collectionalarm: cannot persist alarm transition: %w", err))
	}
}
