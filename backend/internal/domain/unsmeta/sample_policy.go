package unsmeta

import "errors"

var ErrSamplePolicy = errors.New("invalid sample policy")
var ErrSampleHistoryDisabled = errors.New("sample history is disabled for this collection")

const (
	SamplePersistenceExisting = "existing"
	SamplePersistenceNone     = "none"
)

type SamplePolicy struct {
	RealtimeStream SampleRealtimePolicy    `json:"realtimeStream,omitempty"`
	Persistence    SamplePersistencePolicy `json:"persistence,omitempty"`
}

type SampleRealtimePolicy struct {
	Enabled bool `json:"enabled,omitempty"`
}

type SamplePersistencePolicy struct {
	Mode string `json:"mode,omitempty"`
}

func (p *SamplePolicy) Validate() error {
	if p == nil {
		return nil
	}
	switch p.Persistence.Mode {
	case "", SamplePersistenceExisting, SamplePersistenceNone:
		return nil
	default:
		return ErrSamplePolicy
	}
}

func (p *SamplePolicy) StoreHistory() bool {
	return p == nil || p.Persistence.Mode != SamplePersistenceNone
}

func (p *SamplePolicy) PublishRealtime() bool {
	return p != nil && p.RealtimeStream.Enabled
}
