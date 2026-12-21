package collectionalarm

import (
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

type candidate struct {
	lastAt          time.Time
	startupUntil    time.Time
	lastGood        time.Time
	since           time.Time
	phase           string
	reason          string
	value           float64
	hasValue        bool
	failures        int
	recent          [maxFailCount]runtimeOutcome
	recentAt        int
	interest        uint64
	observedState   stateScalar
	lastSampleMS    int64
	rateBaseline    float64
	hasRateBaseline bool
	qualitySeries   qualitySeries
}

type runtimeOutcome struct {
	identity string
	failed   bool
}

func alarmKey(ruleID, polarity string) string { return ruleID + "\x00" + polarity }

func isRemovedLimit(key string, rule Rule) bool {
	return (rule.High == nil && strings.HasSuffix(key, "\x00high")) ||
		(rule.Low == nil && strings.HasSuffix(key, "\x00low"))
}

func (s *Service) evaluate(batch observationBatch, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dropped := s.dropped.Load()
	if dropped != s.observedDrop {
		clear(s.candidates)
		clear(s.watches)
		clear(s.periodicWatches)
		s.observedDrop = dropped
	}
	index := s.index.Load()
	active := s.active.Load()
	if active != s.activeSeen {
		for _, rule := range index.rules {
			if !active.unchanged(s.activeSeen, rule.Binding) {
				for _, variant := range []string{"", "high", "low"} {
					delete(s.candidates, alarmKey(rule.ID, variant))
				}
				s.armMissing(rule, active, now)
			}
		}
		for source := range s.watches {
			if active != nil && !active.sources[source] {
				delete(s.watches, source)
			}
		}
		for source := range s.periodicWatches {
			if !index.periodicActive(active, source) {
				delete(s.periodicWatches, source)
			}
		}
		s.activeSeen = active
	}
	var next *localState
	if batch.loss == dropped && active.permits(batch.binding, true) {
		if batch.periodic {
			s.applyPeriodicSource(&next, index, active, batch.watch, now)
		} else {
			watch := batch.watch
			if s.applyWatch(index, watch, false) && index.periodicActive(active, watch.sourceID) &&
				(watch.ready || watch.fault) {
				s.observeSharedSource(&next, index, watch, false)
			}
		}
		for _, input := range batch.items {
			rule := input.rule
			if index.rules[rule.ID] != rule || !index.permitsRule(active, rule) || input.at.UnixMilli() < rule.appliedAt || input.at.After(now) {
				continue
			}
			if rule.Kind == KindSourceWatch && index.periodicActive(active, rule.Binding.SourceID) {
				continue
			}
			if rule.High != nil {
				s.observe(&next, input, "high", batch.sampleTimeMS)
			}
			if rule.Low != nil {
				s.observe(&next, input, "low", batch.sampleTimeMS)
			}
			if rule.Kind != KindThreshold {
				sampleTimeMS := batch.sampleTimeMS
				// The scheduler's receipt can precede the actual read, but a
				// future time at evaluation cannot establish freshness.
				if rule.Kind == KindStale && sampleTimeMS > now.UnixMilli() {
					sampleTimeMS = 0
				}
				s.observe(&next, input, "", sampleTimeMS)
			}
		}
	}
	// Deadline decisions require an empty queue so a delayed normal
	// observation cannot turn two excursions into one continuous alarm.
	if len(batch.items) == 0 && batch.watch.sourceID == 0 && len(s.queue) == 0 {
		s.finishUnavailableSourceRules(&next, index, active, now)
		for _, rule := range index.rules {
			if index.permitsRule(active, rule) {
				s.advance(&next, rule, now)
			}
		}
	}
	if next != nil {
		if err := s.replaceState(*next, false); err != nil {
			s.reportPersistenceError(err, now)
		}
	}
}

// An authoritative active interval may establish a fresh start before its
// first committed sample. A source-backed interval also needs a known watch.
func (s *Service) armMissing(rule *compiledRule, active *activeStreams, now time.Time) {
	if active != nil && rule.Kind == KindMissing && active.permits(rule.Binding, false) &&
		s.canArmMissing(rule) {
		s.candidates[alarmKey(rule.ID, "")] = &candidate{lastGood: now, startupUntil: now.Add(duration(rule.GraceMS))}
	}
}

func (s *Service) canArmMissing(rule *compiledRule) bool {
	source := rule.Binding.SourceID
	if periodicDependency(rule.Rule) {
		return s.periodicWatches[source].ready
	}
	return source == 0 || s.watches[source].ready
}

func (s *Service) applyPeriodicSource(next **localState, index *ruleIndex, active *activeStreams, observed watchObservation, now time.Time) {
	source := observed.sourceID
	if !index.periodicActive(active, source) || observed.at.After(now) || !s.applyWatch(index, observed, true) {
		return
	}
	s.observeSharedSource(next, index, observed, true)
}

func (s *Service) observeSharedSource(next **localState, index *ruleIndex, observed watchObservation, periodic bool) {
	source := observed.sourceID
	rules := index.runtime[runtimeKey{KindSourceWatch, source}]
	explicit := index.automatic[rules[0].ID] == nil
	if !periodic && !explicit {
		return
	}
	if observed.ready {
		interval := s.periodicWatches[source]
		if periodic && explicit && s.watches[source].fault || !periodic && !interval.at.IsZero() && !interval.ready {
			return
		}
	}
	// Reuse an incident already opened by this Source's configured watch.
	rule := rules[0]
	for _, candidate := range rules {
		if s.openState(*next, alarmKey(candidate.ID, "")).ID != "" {
			rule = candidate
			break
		}
	}
	interest := rule.runtimeInterest.Load()
	if !observed.ready {
		interest = rule.runtimeInterest.Add(1)
	}
	if interest != 0 {
		s.observe(next, observation{rule: rule, at: observed.at, failed: !observed.ready,
			detail: "sourceWatchFailed", interest: interest}, "", 0)
	}
}

func (s *Service) applyWatch(index *ruleIndex, observed watchObservation, periodic bool) bool {
	if observed.sourceID == 0 {
		return false
	}
	watches := s.watches
	if periodic {
		watches = s.periodicWatches
	}
	previous := watches[observed.sourceID]
	if !observed.at.After(previous.at) {
		return false
	}
	observed.validAfter = previous.validAfter
	if !periodic && !observed.ready {
		observed.fault = observed.fault || previous.fault
	}
	if !observed.ready || periodic && !previous.ready {
		observed.validAfter = observed.at
	}
	watches[observed.sourceID] = observed
	if observed.ready == previous.ready && !previous.at.IsZero() {
		return true
	}
	for _, rule := range index.rules {
		if isRuntime(rule.Kind) || rule.Binding.SourceID != observed.sourceID ||
			periodicDependency(rule.Rule) != periodic || !s.activeSeen.permits(rule.Binding, false) {
			continue
		}
		for _, variant := range []string{"", "high", "low"} {
			key := alarmKey(rule.ID, variant)
			delete(s.candidates, key)
		}
		// Reconnecting is a valid new starting point for monitoring
		// missing data, but not a successful value or quality observation.
		if observed.ready && rule.Kind == KindMissing {
			start := time.UnixMilli(rule.appliedAt)
			if observed.at.After(start) {
				start = observed.at
			}
			s.candidates[alarmKey(rule.ID, "")] = &candidate{lastGood: start, startupUntil: start.Add(duration(rule.GraceMS))}
		}
	}
	return true
}

func (s *Service) openState(next *localState, key string) Event {
	if next != nil {
		return next.Active[key]
	}
	return s.durable.Active[key]
}

func (s *Service) observe(next **localState, input observation, polarity string, sampleTimeMS int64) {
	rule := input.rule
	binding := rule.Binding
	if !isRuntime(rule.Kind) {
		watch := s.watches[binding.SourceID]
		periodic := periodicDependency(rule.Rule)
		if periodic {
			watch = s.periodicWatches[binding.SourceID]
		}
		if !watch.ready && (periodic || !watch.at.IsZero()) {
			return
		}
		if input.at.Before(watch.validAfter) {
			// A successful scheduled read precedes Sample commit, but both
			// carry the receipt timestamp from admission of the same timer run.
			if !periodic || watch.entry != (activeEntry{binding.StreamID, binding.EntryID}) ||
				input.at.UnixMilli() != watch.receiptMS {
				return
			}
			input.at = watch.at
		}
	}
	key := alarmKey(rule.ID, polarity)
	current := s.candidates[key]
	open := s.openState(*next, key)
	if current == nil {
		current = &candidate{}
		s.candidates[key] = current
	}
	timed := (rule.Kind == KindState || rule.Kind == KindRate) && sampleTimeMS > 0
	if timed && sampleTimeMS <= current.lastSampleMS {
		return
	}
	canShareReceiptTime := timed || isDataQuality(rule.Kind) && sampleTimeMS > 0 ||
		input.protocol && !goodQuality(input.quality)
	if input.at.Before(current.lastAt) || (input.at.Equal(current.lastAt) && !canShareReceiptTime) {
		return
	}
	previous := current.lastAt
	current.lastAt = input.at

	switch rule.Kind {
	case KindThreshold:
		if !goodQuality(input.quality) || !input.numeric {
			current.clearPhase()
			return
		}
		if rule.ExpectedIntervalMS > 0 && input.at.Sub(previous) > sampleTolerance(rule) {
			current.clearPhase()
		}
		trigger, recovered := thresholdCondition(rule, polarity, input.value)
		current.setPhase(open.ID != "", trigger, recovered, input.at, polarity, input.value, true)
		s.maybeTransition(next, key, rule, current, input.at)
	case KindQuality:
		if rule.ExpectedIntervalMS > 0 && input.at.Sub(previous) > sampleTolerance(rule) {
			current.clearPhase()
		}
		acceptable := goodQuality(input.quality)
		current.setPhase(open.ID != "", badQuality(input.quality), acceptable, input.at, input.quality, 0, false)
		s.maybeTransition(next, key, rule, current, input.at)
	case KindState:
		priorSampleMS := current.lastSampleMS
		if timed {
			current.lastSampleMS = sampleTimeMS
		}
		state := (stateScalar{kind: input.stateKind, text: input.detail, integer: int64(input.value)}).decodedNumber()
		if state.kind == invalidState {
			current.clearPhase()
			return
		}
		if rule.ExpectedIntervalMS > 0 {
			maxGap := sampleTolerance(rule)
			if input.at.Sub(previous) > maxGap || timed && priorSampleMS > 0 && sampleTimeMS-priorSampleMS > maxGap.Milliseconds() {
				current.clearPhase()
			}
		}
		matched := state == rule.stateValue
		reason := "stateMatched"
		if !matched {
			reason = "stateChanged"
		}
		current.setPhase(open.ID != "", matched, !matched, input.at, reason, 0, false)
		if current.phase != "" {
			current.observedState = state
		}
		s.maybeTransition(next, key, rule, current, input.at)
	case KindRate:
		rate, valid := current.observeRate(input, sampleTimeMS, previous)
		if !valid {
			current.clearPhase()
			return
		}
		exceeded := rate > *rule.RateLimit
		reason := "rateNormal"
		if exceeded {
			reason = "rateExceeded"
		}
		current.setPhase(open.ID != "", exceeded, !exceeded, input.at, reason, rate, true)
		s.maybeTransition(next, key, rule, current, input.at)
	case KindStale:
		current.evaluateStale(input, sampleTimeMS, open.ID != "")
		s.maybeTransition(next, key, rule, current, input.at)
	case KindFlat:
		current.evaluateFlat(input, sampleTimeMS, open.ID != "")
		s.maybeTransition(next, key, rule, current, input.at)
	case KindFrequency:
		current.evaluateFrequency(input, sampleTimeMS, open.ID != "")
		s.maybeTransition(next, key, rule, current, input.at)
	case KindMissing:
		if input.protocol {
			return
		}
		if input.present && goodQuality(input.quality) {
			if input.at.Sub(current.lastGood) > missingTimeout(rule) {
				current.clearPhase()
			}
			current.lastGood = input.at
			if open.ID != "" {
				current.setPhase(true, false, true, input.at, "sampleResumed", 0, false)
				s.maybeTransition(next, key, rule, current, input.at)
			} else {
				current.clearPhase()
			}
		} else if open.ID != "" {
			current.clearPhase()
		}
	default:
		if current.seen(input.identity, input.failed) {
			return
		}
		if input.failed {
			current.failures++
			current.setPhase(open.ID != "", true, false, input.at, input.detail, 0, false)
		} else {
			current.interest = input.interest
			current.failures = 0
			current.setPhase(open.ID != "", false, true, input.at, "runtimeRecovered", 0, false)
		}
		s.maybeTransition(next, key, rule, current, input.at)
		if !input.failed && current.phase == "" && open.ID == "" {
			rule.runtimeInterest.CompareAndSwap(input.interest, 0)
		}
	}
}

func (c *candidate) observeRate(input observation, sampleTimeMS int64, previous time.Time) (float64, bool) {
	elapsedMS := sampleTimeMS - c.lastSampleMS
	baseline, hadBaseline := c.rateBaseline, c.hasRateBaseline
	c.hasRateBaseline = sampleTimeMS > 0 && goodQuality(input.quality) && input.numeric
	if sampleTimeMS > 0 {
		c.lastSampleMS = sampleTimeMS
	}
	if !c.hasRateBaseline {
		return 0, false
	}
	c.rateBaseline = input.value
	if !hadBaseline {
		return 0, false
	}
	if input.rule.ExpectedIntervalMS > 0 {
		maxGap := sampleTolerance(input.rule)
		if elapsedMS > maxGap.Milliseconds() || input.at.Sub(previous) > maxGap {
			return 0, false
		}
	}
	seconds := float64(elapsedMS) / 1000
	delta := input.value - baseline
	rate := math.Abs(delta / seconds)
	if !finite(delta) && seconds > 1 {
		// Preserve representable rates when the difference alone overflows.
		rate = math.Abs(input.value/seconds - baseline/seconds)
	}
	return rate, finite(rate)
}

func (s *Service) advance(next **localState, rule *compiledRule, now time.Time) {
	if rule.Kind == KindMissing {
		key := alarmKey(rule.ID, "")
		current := s.candidates[key]
		if current == nil || current.lastGood.IsZero() {
			return
		}
		open := s.openState(*next, key)
		deadline := current.lastGood.Add(missingTimeout(rule))
		if deadline.Before(current.startupUntil) {
			deadline = current.startupUntil
		}
		if !now.Before(deadline) {
			if open.ID != "" {
				current.clearPhase()
				return
			}
			current.setPhase(false, true, false, deadline, "sampleMissing", 0, false)
		}
		s.maybeTransition(next, key, rule, current, now)
		return
	}
	if isRuntime(rule.Kind) {
		key := alarmKey(rule.ID, "")
		if current := s.candidates[key]; current != nil {
			s.maybeTransition(next, key, rule, current, now)
		}
		return
	}
	// Polling and periodic rules advance on fresh observations. A tracked
	// change subscription may advance a known state without a duplicate sample.
	if rule.Kind == KindState || rule.Kind == KindRate || isDataQuality(rule.Kind) || rule.ExpectedIntervalMS != 0 ||
		rule.Binding.ResourceRef == "" || !s.watches[rule.Binding.SourceID].ready {
		return
	}
	for _, variant := range []string{"", "high", "low"} {
		key := alarmKey(rule.ID, variant)
		if current := s.candidates[key]; current != nil {
			s.maybeTransition(next, key, rule, current, now)
		}
	}
}

func (s *Service) finishUnavailableSourceRules(next **localState, index *ruleIndex, active *activeStreams, now time.Time) {
	for key, event := range s.durable.Active {
		if event.Rule.Kind != KindSourceWatch {
			continue
		}
		source := event.Rule.Binding.SourceID
		rule := index.rules[event.Rule.ID]
		if rule != nil && index.automatic[rule.ID] == nil || index.periodicActive(active, source) ||
			s.durable.Rules[event.Rule.ID].Enabled {
			continue
		}
		s.stageTransitions(next)
		if err := s.addTransition(*next, key, event.Rule, StateResolved, "ruleDisabled", now.UnixMilli(), nil, nil); err != nil {
			s.reportPersistenceError(err, now)
			continue
		}
		delete(s.candidates, key)
		delete(s.periodicWatches, source)
	}
}

func (s *Service) maybeTransition(next **localState, key string, rule *compiledRule, current *candidate, at time.Time) {
	if current.phase == "" {
		return
	}
	open := s.openState(*next, key).ID != ""
	if (current.phase == StateOpen) == open {
		if current.phase == StateResolved && isRuntime(rule.Kind) {
			rule.runtimeInterest.CompareAndSwap(current.interest, 0)
		}
		current.clearPhase()
		return
	}
	wait := rule.DelayMS
	if current.phase == StateResolved {
		wait = rule.RecoveryMS
	} else if rule.Kind == KindMissing || rule.Kind == KindStale || rule.Kind == KindFlat {
		wait = 0 // These conditions already include their configured duration.
	} else if isRuntime(rule.Kind) && current.failures < max(1, rule.FailCount) {
		return
	}
	if at.Sub(current.since) < duration(wait) {
		return
	}
	var value *float64
	if current.hasValue {
		number := current.value
		value = &number
	}
	s.stageTransitions(next)
	reason := current.reason
	if reason == "" {
		reason = rule.Kind
	}
	if err := s.addTransition(*next, key, rule.Rule, current.phase, reason, at.UnixMilli(), value, current.observedState.json()); err != nil {
		s.reportPersistenceError(err, at)
		return
	}
}

func (s *Service) stageTransitions(next **localState) {
	if *next == nil {
		staged := s.durable
		if s.diskEvents {
			staged.Active = maps.Clone(staged.Active)
			staged.Pending = slices.Clone(staged.Pending)
			staged.LocalPending = slices.Clone(staged.LocalPending)
		}
		*next = &staged
	}
}

func thresholdCondition(rule *compiledRule, polarity string, value float64) (trigger, recovered bool) {
	if polarity == "high" {
		return value > *rule.High, value <= *rule.High-rule.Hysteresis
	}
	return value < *rule.Low, value >= *rule.Low+rule.Hysteresis
}

func missingTimeout(rule *compiledRule) time.Duration {
	if rule.DelayMS > 0 {
		return duration(rule.DelayMS)
	}
	return 3 * duration(rule.ExpectedIntervalMS)
}

func sampleTolerance(rule *compiledRule) time.Duration {
	return duration(rule.ExpectedIntervalMS) + duration(rule.GraceMS)
}

func (c *candidate) clearPhase() {
	c.phase, c.reason, c.hasValue = "", "", false
	c.since = time.Time{}
	c.observedState = stateScalar{}
}

func (c *candidate) setPhase(open, trigger, recover bool, at time.Time, reason string, value float64, hasValue bool) {
	var desired string
	switch {
	case !open && trigger:
		desired = StateOpen
	case open && recover:
		desired = StateResolved
	default:
		c.clearPhase()
		return
	}
	if desired != c.phase {
		c.since, c.phase = at, desired
	}
	c.reason, c.value, c.hasValue = reason, value, hasValue
}

func (c *candidate) seen(identity string, failed bool) bool {
	if identity == "" || !validText(identity, maxIdentifierLen, false) {
		return false
	}
	outcome := runtimeOutcome{identity, failed}
	if slices.Contains(c.recent[:], outcome) {
		return true
	}
	c.recent[c.recentAt] = outcome
	c.recentAt = (c.recentAt + 1) % len(c.recent)
	return false
}
