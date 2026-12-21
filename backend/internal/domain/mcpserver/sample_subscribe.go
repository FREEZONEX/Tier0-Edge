package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/samplestream"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const sampleSubscribeToolName = "uns_sample_subscribe"

const sampleSubscribeToolDescription = "Collect one bounded batch of live Sample events from a temporary subscription. Supply either subscriptionId for an existing authorized subscription, or collectionId with 1..200 recordIds to create and remove a temporary subscription inside this call. Returns snapshot, change and reset events with the same payloads as GET /uns/samples:subscribe, then closes the connection after maxEvents or timeoutMs. Samples may be missed, there is no Last-Event-ID replay, and state is single-process. Repeat calls with the same subscriptionId to observe later changes; use the uns_sample_subscription_* tools to create, inspect, update or delete subscriptions. This is not a long-lived stream."

type sampleSubscribeInput struct {
	SubscriptionID  string   `json:"subscriptionId,omitempty" jsonschema:"Existing authorized Sample subscription ID; mutually exclusive with collectionId and recordIds"`
	CollectionID    string   `json:"collectionId,omitempty" jsonschema:"Collection ID for an ad-hoc temporary subscription; requires recordIds"`
	RecordIDs       []string `json:"recordIds,omitempty" jsonschema:"1..200 unique Record IDs in collectionId for an ad-hoc temporary subscription"`
	IncludeSnapshot *bool    `json:"includeSnapshot,omitempty" jsonschema:"Send current cached snapshots before waiting for changes; default true"`
	FreshnessMs     int64    `json:"freshnessMs,omitempty" jsonschema:"Optional freshness window from receivedAt, 1..86400000 milliseconds; omitted or 0 reports freshness as unknown"`
	MaxEvents       int      `json:"maxEvents,omitempty" jsonschema:"Stop after this many events, 1..200; default 50"`
	TimeoutMs       int64    `json:"timeoutMs,omitempty" jsonschema:"Wait up to this many milliseconds for events, 100..30000; default 5000"`
}

func sampleSubscribeOperation() (unsv2.ResourceOperation, bool) {
	return unsv2.FindResourceOperation("sampleSubscribe")
}

func sampleSubscribeAllowed(ctx context.Context) bool {
	if !permitted(ctx, "uns.read") {
		return false
	}
	operation, ok := sampleSubscribeOperation()
	return ok && unsv2.ResourceAllowed(ctx, operation)
}

func (s *Service) addSampleSubscribeTool(server *mcp.Server, subject contextx.Subject) {
	ctx := contextx.WithSubject(context.Background(), subject)
	if !sampleSubscribeAllowed(ctx) {
		return
	}
	mcp.AddTool(server, readOnlyTool(sampleSubscribeToolName, sampleSubscribeToolDescription), func(callCtx context.Context, _ *mcp.CallToolRequest, input sampleSubscribeInput) (*mcp.CallToolResult, any, error) {
		callCtx = contextx.WithSubject(callCtx, subject)
		if !sampleSubscribeAllowed(callCtx) {
			return finish(nil, &unsv2.Fault{Code: "FORBIDDEN", Message: "Sample subscription scope is missing"})
		}
		includeSnapshot := true
		if input.IncludeSnapshot != nil {
			includeSnapshot = *input.IncludeSnapshot
		}
		maxEvents := input.MaxEvents
		if maxEvents == 0 {
			maxEvents = 50
		}
		if maxEvents < 1 || maxEvents > 200 {
			return finish(nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "maxEvents", Message: "maxEvents must be between 1 and 200"})
		}
		timeoutMs := input.TimeoutMs
		if timeoutMs == 0 {
			timeoutMs = 5000
		}
		if timeoutMs < 100 || timeoutMs > 30000 {
			return finish(nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "timeoutMs", Message: "timeoutMs must be between 100 and 30000"})
		}
		if input.FreshnessMs < 0 || input.FreshnessMs > (24*time.Hour).Milliseconds() {
			return finish(nil, &unsv2.Fault{Code: "INVALID_REQUEST", Path: "freshnessMs", Message: "freshnessMs must be between 0 and 86400000"})
		}
		events, err := s.uns.CollectSampleStream(callCtx, unsv2.SampleStreamCollectInput{
			SubscriptionID:  input.SubscriptionID,
			CollectionID:    input.CollectionID,
			RecordIDs:       input.RecordIDs,
			IncludeSnapshot: includeSnapshot,
			FreshnessWindow: time.Duration(input.FreshnessMs) * time.Millisecond,
			MaxEvents:       maxEvents,
			Timeout:         time.Duration(timeoutMs) * time.Millisecond,
		})
		if err != nil {
			return finish(nil, err)
		}
		value, err := sampleSubscribeResult(events, input.SubscriptionID)
		if err != nil {
			return finish(nil, err)
		}
		return finish(value, nil)
	})
}

func sampleSubscribeResult(events []samplestream.CollectedEvent, subscriptionID string) (map[string]any, error) {
	if events == nil {
		events = []samplestream.CollectedEvent{}
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return nil, err
	}
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	mode := "direct"
	if subscriptionID != "" {
		mode = "subscription"
	}
	value := map[string]any{"mode": mode, "eventCount": len(events), "events": sanitize(decoded)}
	if subscriptionID != "" {
		value["subscriptionId"] = subscriptionID
	}
	return value, nil
}
