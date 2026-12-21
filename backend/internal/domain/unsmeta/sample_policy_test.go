package unsmeta

import (
	"errors"
	"testing"
)

func TestSamplePolicyDefaultsAndModes(t *testing.T) {
	var missing *SamplePolicy
	if err := missing.Validate(); err != nil || !missing.StoreHistory() || missing.PublishRealtime() {
		t.Fatal("missing policy must preserve historical writes with realtime disabled")
	}
	cases := []struct {
		name    string
		policy  SamplePolicy
		store   bool
		publish bool
	}{
		{"existing without stream", SamplePolicy{Persistence: SamplePersistencePolicy{Mode: SamplePersistenceExisting}}, true, false},
		{"existing with stream", SamplePolicy{Persistence: SamplePersistencePolicy{Mode: SamplePersistenceExisting}, RealtimeStream: SampleRealtimePolicy{Enabled: true}}, true, true},
		{"no history with stream", SamplePolicy{Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}, RealtimeStream: SampleRealtimePolicy{Enabled: true}}, false, true},
		{"no history or stream", SamplePolicy{Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.policy.Validate(); err != nil || tc.policy.StoreHistory() != tc.store || tc.policy.PublishRealtime() != tc.publish {
				t.Fatalf("unexpected policy behavior: %v", err)
			}
		})
	}
	if err := (&SamplePolicy{Persistence: SamplePersistencePolicy{Mode: "batch"}}).Validate(); !errors.Is(err, ErrSamplePolicy) {
		t.Fatalf("unknown persistence mode accepted: %v", err)
	}
}

func TestSamplePolicyCollectionValidation(t *testing.T) {
	valid := Document{Name: "Machines", RecordSchema: &Schema{Type: "object"}, SampleSchema: &Schema{Type: "object"}, SamplePolicy: &SamplePolicy{RealtimeStream: SampleRealtimePolicy{Enabled: true}, Persistence: SamplePersistencePolicy{Mode: SamplePersistenceNone}}}
	if err := valid.Validate("collection"); err != nil {
		t.Fatalf("valid Sample policy: %v", err)
	}
	noSchema := valid
	noSchema.SampleSchema = nil
	if err := noSchema.Validate("collection"); err == nil {
		t.Fatal("Sample policy accepted without Sample schema")
	}
	if err := valid.Validate("topic"); err == nil {
		t.Fatal("Sample policy accepted on Topic")
	}
	unknown := valid
	unknown.SamplePolicy = &SamplePolicy{Persistence: SamplePersistencePolicy{Mode: "batch"}}
	if err := unknown.Validate("collection"); err == nil {
		t.Fatal("unknown persistence mode accepted")
	}
	var parsed Document
	if err := Parse(map[string]any{"name": "Machines", "recordSchema": map[string]any{"type": "object"}, "sampleSchema": map[string]any{"type": "object"}, "samplePolicy": map[string]any{"realtimeStream": map[string]any{"enabled": true}, "persistence": map[string]any{"mode": "none"}}}, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.SamplePolicy == nil || parsed.SamplePolicy.StoreHistory() || !parsed.SamplePolicy.PublishRealtime() {
		t.Fatal("policy did not round-trip")
	}
}
