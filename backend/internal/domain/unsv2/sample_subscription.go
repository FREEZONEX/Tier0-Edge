package unsv2

import (
	"context"
	"errors"
	"time"

	"backend/internal/infra/samplestream"
)

type SampleSubscriptionUpdate struct {
	SubscriptionID  string   `json:"subscriptionId"`
	CollectionID    string   `json:"collectionId"`
	RecordIDs       []string `json:"recordIds"`
	ExpectedVersion uint64   `json:"expectedVersion"`
}

func sampleSubscriptionError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, samplestream.ErrNotFound):
		return problem("NOT_FOUND", "subscription or Record not found")
	case errors.Is(err, samplestream.ErrConflict):
		return problem("VERSION_CONFLICT", "subscription version or Collection changed")
	case errors.Is(err, samplestream.ErrCapacity):
		return &Fault{Code: "TEMPORARILY_UNAVAILABLE", Reason: "SUBSCRIPTION_LIMIT", Message: "sample subscription capacity exceeded", Retryable: true}
	case errors.Is(err, samplestream.ErrInvalid):
		return invalid("request", "invalid sample subscription")
	default:
		return err
	}
}

func (s *Service) CreateSampleSubscription(ctx context.Context) (samplestream.Definition, error) {
	_, owner, err := s.sampleSubscriptionIdentity(ctx)
	if err != nil {
		return samplestream.Definition{}, err
	}
	if s.sampleRegistry == nil {
		return samplestream.Definition{}, problem("TEMPORARILY_UNAVAILABLE", "sample subscription unavailable")
	}
	result, err := s.sampleRegistry.Create(owner)
	return result, sampleSubscriptionError(err)
}

func (s *Service) GetSampleSubscription(ctx context.Context, id string) (samplestream.Definition, error) {
	_, owner, err := s.sampleSubscriptionIdentity(ctx)
	if err != nil {
		return samplestream.Definition{}, err
	}
	if s.sampleRegistry == nil {
		return samplestream.Definition{}, problem("TEMPORARILY_UNAVAILABLE", "sample subscription unavailable")
	}
	result, err := s.sampleRegistry.Get(owner, id)
	if err != nil {
		return samplestream.Definition{}, sampleSubscriptionError(err)
	}
	if len(result.RecordIDs) > 0 {
		_, authorizedOwner, err := s.AuthorizeSampleSubscription(ctx, result.CollectionID, result.RecordIDs)
		if err != nil {
			return samplestream.Definition{}, err
		}
		if authorizedOwner != owner {
			return samplestream.Definition{}, problem("FORBIDDEN", "subscription identity changed")
		}
	}
	return result, nil
}

func (s *Service) UpdateSampleSubscription(ctx context.Context, input SampleSubscriptionUpdate, add bool) (samplestream.Definition, error) {
	if !add {
		return s.unregisterSampleRecords(ctx, input)
	}
	current, err := s.GetSampleSubscription(ctx, input.SubscriptionID)
	if err != nil {
		return samplestream.Definition{}, err
	}
	_, owner, err := s.AuthorizeSampleSubscription(ctx, input.CollectionID, input.RecordIDs)
	if err != nil {
		return samplestream.Definition{}, err
	}
	if current.CollectionID != "" && current.CollectionID != input.CollectionID {
		return samplestream.Definition{}, problem("VERSION_CONFLICT", "subscription Collection changed")
	}
	result, err := s.sampleRegistry.Modify(owner, input.SubscriptionID, input.CollectionID, input.RecordIDs, input.ExpectedVersion, add)
	return result, sampleSubscriptionError(err)
}

func (s *Service) unregisterSampleRecords(ctx context.Context, input SampleSubscriptionUpdate) (samplestream.Definition, error) {
	_, owner, err := s.sampleSubscriptionIdentity(ctx)
	if err != nil {
		return samplestream.Definition{}, err
	}
	if s.sampleRegistry == nil {
		return samplestream.Definition{}, problem("TEMPORARILY_UNAVAILABLE", "sample subscription unavailable")
	}
	current, err := s.sampleRegistry.Get(owner, input.SubscriptionID)
	if err != nil {
		return samplestream.Definition{}, sampleSubscriptionError(err)
	}
	if current.Version != input.ExpectedVersion || current.CollectionID != input.CollectionID {
		return samplestream.Definition{}, problem("VERSION_CONFLICT", "subscription version or Collection changed")
	}
	removed := make(map[string]struct{}, len(input.RecordIDs))
	for _, id := range input.RecordIDs {
		removed[id] = struct{}{}
	}
	remaining := make([]string, 0, len(current.RecordIDs))
	for _, id := range current.RecordIDs {
		if _, ok := removed[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	if len(remaining) > 0 {
		_, authorizedOwner, err := s.AuthorizeSampleSubscription(ctx, input.CollectionID, remaining)
		if err != nil {
			return samplestream.Definition{}, err
		}
		if authorizedOwner != owner {
			return samplestream.Definition{}, problem("FORBIDDEN", "subscription identity changed")
		}
	}
	result, err := s.sampleRegistry.Modify(owner, input.SubscriptionID, input.CollectionID, input.RecordIDs, input.ExpectedVersion, false)
	return result, sampleSubscriptionError(err)
}

func (s *Service) DeleteSampleSubscription(ctx context.Context, id string) error {
	_, owner, err := s.sampleSubscriptionIdentity(ctx)
	if err != nil {
		return err
	}
	if s.sampleRegistry == nil {
		return problem("TEMPORARILY_UNAVAILABLE", "sample subscription unavailable")
	}
	return sampleSubscriptionError(s.sampleRegistry.Delete(owner, id))
}

func (s *Service) executeSampleSubscriptions(ctx context.Context, operation string, raw []byte) (any, bool, error) {
	switch operation {
	case "sampleSubscriptionCreate":
		var request struct{}
		if err := Decode(raw, &request); err != nil {
			return nil, true, err
		}
		result, err := s.CreateSampleSubscription(ctx)
		return result, true, err
	case "sampleSubscriptionGet", "sampleSubscriptionDelete":
		var request struct {
			SubscriptionID string `json:"subscriptionId"`
		}
		if err := Decode(raw, &request); err != nil {
			return nil, true, err
		}
		if operation == "sampleSubscriptionGet" {
			result, err := s.GetSampleSubscription(ctx, request.SubscriptionID)
			return result, true, err
		}
		if err := s.DeleteSampleSubscription(ctx, request.SubscriptionID); err != nil {
			return nil, true, err
		}
		return map[string]bool{"deleted": true}, true, nil
	case "sampleSubscriptionRegister", "sampleSubscriptionUnregister":
		var request SampleSubscriptionUpdate
		if err := Decode(raw, &request); err != nil {
			return nil, true, err
		}
		result, err := s.UpdateSampleSubscription(ctx, request, operation == "sampleSubscriptionRegister")
		return result, true, err
	default:
		return nil, false, nil
	}
}

type SampleStreamCollectInput struct {
	SubscriptionID  string
	CollectionID    string
	RecordIDs       []string
	IncludeSnapshot bool
	FreshnessWindow time.Duration
	MaxEvents       int
	Timeout         time.Duration
}

// CollectSampleStream owns the temporary-registry lifecycle for direct
// collectionId/recordIds requests and returns one bounded set of SSE events.
func (s *Service) CollectSampleStream(ctx context.Context, input SampleStreamCollectInput) ([]samplestream.CollectedEvent, error) {
	if input.MaxEvents < 1 || input.MaxEvents > 200 || input.Timeout <= 0 || input.Timeout > 60*time.Second || input.FreshnessWindow < 0 || input.FreshnessWindow > 24*time.Hour {
		return nil, invalid("request", "invalid bounded sample stream limits")
	}
	if len(input.SubscriptionID) > 128 {
		return nil, invalid("subscriptionId", "subscriptionId is too long")
	}
	if input.SubscriptionID != "" && (input.CollectionID != "" || len(input.RecordIDs) > 0) {
		return nil, invalid("subscriptionId", "subscriptionId and collectionId/recordIds are mutually exclusive")
	}
	if input.SubscriptionID == "" && (input.CollectionID == "" || len(input.RecordIDs) == 0) {
		return nil, invalid("collectionId", "provide subscriptionId or collectionId with 1 to 200 recordIds")
	}
	handler, owner, err := s.SampleStreamHandler(ctx)
	if err != nil {
		return nil, err
	}
	id := input.SubscriptionID
	if id == "" {
		_, authorizedOwner, err := s.AuthorizeSampleSubscription(ctx, input.CollectionID, input.RecordIDs)
		if err != nil {
			return nil, err
		}
		if authorizedOwner != owner {
			return nil, problem("FORBIDDEN", "subscription identity changed")
		}
		definition, err := handler.Registry.Create(owner)
		if err != nil {
			return nil, sampleSubscriptionError(err)
		}
		id = definition.ID
		defer func() { _ = handler.Registry.Delete(owner, id) }()
		if _, err := handler.Registry.Modify(owner, id, input.CollectionID, input.RecordIDs, definition.Version, true); err != nil {
			return nil, sampleSubscriptionError(err)
		}
	}
	handler.FreshnessWindow = input.FreshnessWindow
	events, err := handler.Collect(ctx, owner, id, input.IncludeSnapshot, input.MaxEvents, input.Timeout)
	if err != nil {
		return nil, sampleSubscriptionError(err)
	}
	return events, nil
}

func (s *Service) SampleStreamHandler(ctx context.Context) (*samplestream.StreamHandler, string, error) {
	_, owner, err := s.sampleSubscriptionIdentity(ctx)
	if err != nil {
		return nil, "", err
	}
	if s.sampleHub == nil || s.sampleRegistry == nil {
		return nil, "", problem("TEMPORARILY_UNAVAILABLE", "sample subscription unavailable")
	}
	var revisions map[string]sampleRecordVersion
	var active samplestream.Definition
	authorize := func(ctx context.Context, definition samplestream.Definition) error {
		_, currentOwner, current, err := s.authorizeSampleRecords(ctx, definition.CollectionID, definition.RecordIDs, true)
		if err != nil {
			return err
		}
		if currentOwner != owner {
			return problem("FORBIDDEN", "subscription identity changed")
		}
		revisions, active = current, definition
		return nil
	}
	handler := &samplestream.StreamHandler{
		Hub: s.sampleHub, Registry: s.sampleRegistry, Slots: s.sampleStreamSlots,
		Heartbeat: 10 * time.Second, ReauthorizeEvery: 10 * time.Second,
		Lifetime: 15 * time.Minute, WriteTimeout: 30 * time.Second,
		Throttle: 50 * time.Millisecond, Authorize: authorize,
		AuthorizationUnavailable: func(err error) bool {
			var fault *Fault
			if errors.As(err, &fault) {
				return fault.Code != "FORBIDDEN" && fault.Code != "UNAUTHENTICATED" && fault.Code != "NOT_FOUND"
			}
			return true
		},
		AcceptSample: func(ctx context.Context, sample samplestream.Sample) (bool, error) {
			if sample.RecordRevision <= 0 || sample.RecordInstance == "" {
				return false, nil
			}
			current := revisions[sample.RecordID]
			if sample.RecordInstance != current.Instance || sample.RecordRevision > current.Revision {
				if err := authorize(ctx, active); err != nil {
					return false, err
				}
				current = revisions[sample.RecordID]
			}
			return sample.RecordInstance == current.Instance && sample.RecordRevision == current.Revision, nil
		},
	}
	return handler, owner, nil
}
