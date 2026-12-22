package collectionalarm

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	KindMissing         = "missing"
	KindQuality         = "quality"
	KindThreshold       = "threshold"
	KindState           = "state"
	KindRate            = "rate"
	KindStale           = "stale"
	KindFlat            = "flat"
	KindFrequency       = "frequency"
	KindSourceWatch     = "sourceWatch"
	KindStreamExecution = "streamExecution"
	KindStreamWrite     = "streamWrite"

	StateOpen     = "open"
	StateResolved = "resolved"

	SeverityWarning  = "warning"
	SeverityCritical = "critical"

	maxIdentifierLen = 128
	maxFieldBytes    = 512
	maxResourceLen   = 2048
	maxReasonLen     = 128
	maxFailCount     = 32
	maxDurationMS    = int64(24 * time.Hour / time.Millisecond)
)

var (
	ErrInvalid  = errors.New("collectionalarm: invalid rule or event")
	ErrConflict = errors.New("collectionalarm: rule revision conflict")
	ErrCapacity = errors.New("collectionalarm: local alarm capacity reached")
)

type Binding struct {
	SourceID     int64  `json:"sourceId,string,omitempty"`
	StreamID     int64  `json:"streamId,string,omitempty"`
	VersionID    int64  `json:"versionId,string,omitempty"`
	Generation   string `json:"generation,omitempty"`
	EntryID      string `json:"entryId,omitempty"`
	CollectionID string `json:"collectionId,omitempty"`
	RecordID     string `json:"recordId,omitempty"`
	Field        string `json:"field,omitempty"`
	ResourceRef  string `json:"resourceRef,omitempty"`
	Unit         string `json:"unit,omitempty"`
}

type Recipients struct {
	Mode            string   `json:"mode"`
	UserIDs         []string `json:"userIds,omitempty"`
	GroupIDs        []string `json:"groupIds,omitempty"`
	ConnectorIDs    []string `json:"connectorIds,omitempty"`
	TitleTemplate   string   `json:"titleTemplate,omitempty"`
	MessageTemplate string   `json:"messageTemplate,omitempty"`
}

type Rule struct {
	// Recipients is a directory-local form value. Only immutable references are
	// stored on the Edge and exchanged with its authenticated Fleet Center.
	Recipients                *Recipients     `json:"recipients,omitempty"`
	LocalAudience             string          `json:"localAudience,omitempty"`
	FleetAudience             string          `json:"fleetAudience,omitempty"`
	ID                        string          `json:"id"`
	Revision                  int64           `json:"revision"`
	Kind                      string          `json:"kind"`
	Enabled                   bool            `json:"enabled"`
	Severity                  string          `json:"severity"`
	Binding                   Binding         `json:"binding"`
	High                      *float64        `json:"high,omitempty"`
	Low                       *float64        `json:"low,omitempty"`
	StateValue                json.RawMessage `json:"stateValue,omitempty"`
	RateLimit                 *float64        `json:"rateLimit,omitempty"`
	FrequencyTolerancePercent *float64        `json:"frequencyTolerancePercent,omitempty"`
	DelayMS                   int64           `json:"delayMs"`
	RecoveryMS                int64           `json:"recoveryMs"`
	ExpectedIntervalMS        int64           `json:"expectedIntervalMs"`
	GraceMS                   int64           `json:"graceMs"`
	Hysteresis                float64         `json:"hysteresis"`
	FailCount                 int             `json:"failCount"`
}

type Event struct {
	ID            string          `json:"id"`
	InstanceID    string          `json:"instanceId"`
	Target        string          `json:"target,omitempty"`
	State         string          `json:"state"`
	Reason        string          `json:"reason"`
	Rule          Rule            `json:"rule"`
	OccurredAt    int64           `json:"occurredAt"`
	Value         *float64        `json:"value,omitempty"`
	ObservedState json.RawMessage `json:"observedState,omitempty"`
	Sequence      uint64          `json:"sequence"`
}

func (r Rule) IsPoint() bool {
	b := r.Binding
	return b.StreamID > 0 && b.CollectionID != "" && b.RecordID != "" && r.Kind != KindStreamExecution && r.Kind != KindStreamWrite && r.Kind != KindSourceWatch
}

// Owner identifies the resource that controls access to a configured rule.
func (r Rule) Owner() (streamID, sourceID int64) {
	if r.Kind == KindSourceWatch || r.Binding.StreamID == 0 {
		return 0, r.Binding.SourceID
	}
	return r.Binding.StreamID, 0
}

func (r Rule) Validate() error {
	return r.validate(true)
}

// ValidateDraft validates the submitted rule before binding to a deployed entry.
// The binding step supplies the authoritative cadence for these periodic rules.
func (r Rule) ValidateDraft() error {
	return r.validate(false)
}

func (r Rule) validate(requireCadence bool) error {
	b := r.Binding
	if r.Recipients != nil || !validAudience(r.LocalAudience) || !validAudience(r.FleetAudience) || !validText(r.ID, maxIdentifierLen, true) || r.Revision < 0 ||
		(r.Severity != SeverityWarning && r.Severity != SeverityCritical) ||
		b.SourceID < 0 || b.StreamID < 0 || b.VersionID < 0 ||
		!validText(b.Generation, maxIdentifierLen, true) ||
		!validText(b.EntryID, maxIdentifierLen, true) ||
		!validText(b.CollectionID, maxIdentifierLen, true) ||
		!validText(b.RecordID, maxIdentifierLen, true) ||
		!validField(b.Field) ||
		!validText(b.ResourceRef, maxResourceLen, true) ||
		!validText(b.Unit, maxIdentifierLen, true) ||
		!validDuration(r.DelayMS) || !validDuration(r.RecoveryMS) ||
		!validDuration(r.ExpectedIntervalMS) || !validDuration(r.GraceMS) ||
		!finite(r.Hysteresis) || r.Hysteresis < 0 ||
		r.FailCount < 0 || r.FailCount > maxFailCount {
		return ErrInvalid
	}
	sample := b.StreamID > 0 && b.CollectionID != "" && b.RecordID != ""
	sourceResource := b.SourceID > 0 && b.ResourceRef != ""
	if r.Kind != KindThreshold && (r.High != nil || r.Low != nil || r.Hysteresis != 0) {
		return ErrInvalid
	}
	if r.Kind != KindState && len(r.StateValue) != 0 || r.Kind != KindRate && r.RateLimit != nil ||
		r.Kind != KindFrequency && r.FrequencyTolerancePercent != nil {
		return ErrInvalid
	}
	cadence := !requireCadence || r.ExpectedIntervalMS > 0
	switch r.Kind {
	case KindMissing:
		if sample && b.Field != "" && (!r.Enabled || r.ExpectedIntervalMS > 0) {
			return nil
		}
	case KindQuality:
		if sample || sourceResource {
			return nil
		}
	case KindThreshold:
		if sample && b.Field != "" && validThreshold(r) {
			return nil
		}
	case KindState:
		if sample && b.Field != "" && (len(r.StateValue) == 0 && !r.Enabled || decodeStateScalar(r.StateValue).kind != invalidState) {
			return nil
		}
	case KindRate:
		if sample && b.Field != "" && (r.RateLimit == nil && !r.Enabled ||
			r.RateLimit != nil && finite(*r.RateLimit) && *r.RateLimit > 0) {
			return nil
		}
	case KindStale:
		if sample && b.Field != "" && (!r.Enabled || r.DelayMS > 0) {
			return nil
		}
	case KindFlat:
		if sample && b.Field != "" && (!r.Enabled || r.DelayMS > 0 && cadence) {
			return nil
		}
	case KindFrequency:
		limit := r.FrequencyTolerancePercent
		if sample && b.Field != "" && (!r.Enabled || cadence) &&
			(limit == nil && !r.Enabled || limit != nil && finite(*limit) && *limit >= 0 && *limit <= 100) {
			return nil
		}
	case KindSourceWatch:
		if b.SourceID > 0 {
			return nil
		}
	case KindStreamExecution, KindStreamWrite:
		if b.StreamID > 0 {
			return nil
		}
	}
	return ErrInvalid
}

func (e Event) Validate() error {
	if !validText(e.ID, maxIdentifierLen, false) || !validText(e.InstanceID, maxIdentifierLen, false) ||
		!validText(e.Target, maxIdentifierLen, true) || !validText(e.Reason, maxReasonLen, true) ||
		e.OccurredAt <= 0 || e.Sequence == 0 || (e.Value != nil && !finite(*e.Value)) ||
		(e.State != StateOpen && e.State != StateResolved) || e.Rule.ID == "" || e.Rule.Revision <= 0 {
		return ErrInvalid
	}
	if len(e.ObservedState) != 0 && (e.Rule.Kind != KindState || decodeStateScalar(e.ObservedState).kind == invalidState) {
		return ErrInvalid
	}
	return e.Rule.Validate()
}

func validAudience(key string) bool {
	return key == "" || len(key) == 64 && strings.Trim(key, "0123456789abcdef") == ""
}

func validThreshold(rule Rule) bool {
	if rule.Low == nil && rule.High == nil {
		return !rule.Enabled
	}
	if rule.Low != nil && (!finite(*rule.Low) || !finite(*rule.Low+rule.Hysteresis)) {
		return false
	}
	if rule.High != nil && (!finite(*rule.High) || !finite(*rule.High-rule.Hysteresis)) {
		return false
	}
	return rule.Low == nil || rule.High == nil ||
		(*rule.Low < *rule.High && *rule.Low+rule.Hysteresis <= *rule.High-rule.Hysteresis)
}

func validText(value string, maxLen int, allowEmpty bool) bool {
	return (allowEmpty || value != "") && utf8.ValidString(value) &&
		value == strings.TrimSpace(value) && utf8.RuneCountInString(value) <= maxLen &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func validField(value string) bool {
	return len(value) <= maxFieldBytes && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl)
}

func validDuration(value int64) bool     { return value >= 0 && value <= maxDurationMS }
func duration(value int64) time.Duration { return time.Duration(value) * time.Millisecond }
func finite(value float64) bool          { return !math.IsNaN(value) && !math.IsInf(value, 0) }

func copyRule(rule Rule) Rule {
	if rule.High != nil {
		value := *rule.High
		rule.High = &value
	}
	if rule.Low != nil {
		value := *rule.Low
		rule.Low = &value
	}
	rule.StateValue = bytes.Clone(rule.StateValue)
	if rule.RateLimit != nil {
		value := *rule.RateLimit
		rule.RateLimit = &value
	}
	if rule.FrequencyTolerancePercent != nil {
		value := *rule.FrequencyTolerancePercent
		rule.FrequencyTolerancePercent = &value
	}
	return rule
}

func copyEvent(event Event) Event {
	event.Rule = copyRule(event.Rule)
	event.ObservedState = bytes.Clone(event.ObservedState)
	if event.Value != nil {
		value := *event.Value
		event.Value = &value
	}
	return event
}
