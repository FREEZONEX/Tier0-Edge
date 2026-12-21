package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

// MetadataResourceEvent is a best-effort notification of committed UNS data.
type MetadataResourceEvent struct {
	ObservationRunID      string
	StreamBindingIdentity string
	ObservationSourceID   int64
	MessageID             string
	CollectionID          string
	RecordID              string
	SourceID              int64
	StreamID              int64
	VersionID             int64
	EntryID               string
	ReceivedAt            int64
	Data                  any
	Change                string
	Lineage               []int64
}

type capturedMetadataEventsKey struct{}

type metadataEventRoute struct{ topicID, subject string }

type metadataEventWire struct {
	Change          string    `json:"change"`
	CollectionID    string    `json:"collectionId"`
	Data            any       `json:"data"`
	EntryID         string    `json:"entryId"`
	Lineage         []int64   `json:"lineage"`
	MessageID       string    `json:"messageId"`
	MetadataTopicID string    `json:"metadataTopicId"`
	Origin          string    `json:"origin"`
	ReceivedAt      time.Time `json:"receivedAt"`
	RecordID        string    `json:"recordId"`
	SourceID        int64     `json:"sourceId"`
	StreamID        int64     `json:"streamId"`
	TopicID         int64     `json:"topicId"`
	VersionID       int64     `json:"versionId"`
}

// CaptureMetadataResourceEvents lets an authenticated bulk writer stage its
// notifications in original member order after physical rows have been written.
// The caller must use the same outer transaction and explicitly stage the result.
func CaptureMetadataResourceEvents(ctx context.Context) (context.Context, *[]MetadataResourceEvent) {
	events := []MetadataResourceEvent{}
	return context.WithValue(ctx, capturedMetadataEventsKey{}, &events), &events
}

// MetadataEventSubject hashes typed identities so display names and dots in IDs
// cannot expand the NATS routing scope. It fits the existing EVENTS filter.
func MetadataEventSubject(topicID, collectionID string) string {
	identity := "collection:" + collectionID
	if topicID != "" {
		identity = "topic:" + topicID
	}
	hash := sha256.Sum256([]byte(identity))
	return "tier0.events.topic.meta-" + hex.EncodeToString(hash[:])
}

// EnqueueMetadataResourceEvents collects bounded transaction-local notifications.
// It does not write an Outbox or schedule a persistent/background retry.
func EnqueueMetadataResourceEvents(ctx context.Context, tx *gorm.DB, event MetadataResourceEvent) error {
	return EnqueueCollectionEventBatch(ctx, tx, event.CollectionID, []MetadataResourceEvent{event})
}

// EnqueueCollectionEventBatch resolves Topic routes once for a single Collection.
func EnqueueCollectionEventBatch(ctx context.Context, tx *gorm.DB, collectionID string, events []MetadataResourceEvent) error {
	for _, event := range events {
		if event.CollectionID != collectionID {
			return ErrInvalidArgument
		}
	}
	if captured, _ := ctx.Value(capturedMetadataEventsKey{}).(*[]MetadataResourceEvent); captured != nil {
		*captured = append(*captured, events...)
		return nil
	}
	return stageCollectionEvents(ctx, tx, events, false)
}

// StageProgramWindowEvents rejects a speculative window that cannot fit its
// notifications. Preserve input order even when Collection routes interleave.
func StageProgramWindowEvents(ctx context.Context, tx *gorm.DB, events []MetadataResourceEvent) error {
	return stageCollectionEvents(ctx, tx, events, true)
}

func stageCollectionEvents(ctx context.Context, tx *gorm.DB, events []MetadataResourceEvent, requireCapacity bool) error {
	routes := make(map[string][]metadataEventRoute)
	for _, event := range events {
		if tx == nil || event.CollectionID == "" || len(event.CollectionID) > 128 || event.MessageID == "" || len(event.MessageID) > 128 || event.RecordID == "" || len(event.RecordID) > 128 || event.ReceivedAt <= 0 || len(event.Lineage) > 32 {
			return ErrInvalidArgument
		}
		resolved, ok := routes[event.CollectionID]
		if !ok {
			var topics []UnsMeta
			if err := tx.WithContext(ctx).Where("kind='topic' AND deleted_at=0 AND data->>'collectionId'=? AND COALESCE(data->>'viewMode','records') IN ('records','')", event.CollectionID).Order("id").Find(&topics).Error; err != nil {
				return err
			}
			if len(topics) > 1000 {
				return ErrInvalidArgument
			}
			resolved = make([]metadataEventRoute, 1, len(topics)+1)
			resolved[0] = metadataEventRoute{subject: MetadataEventSubject("", event.CollectionID)}
			for _, topic := range topics {
				resolved = append(resolved, metadataEventRoute{topic.ID, MetadataEventSubject(topic.ID, event.CollectionID)})
			}
			routes[event.CollectionID] = resolved
		}
		if err := stageMetadataResourceEvent(tx, event, resolved, requireCapacity); err != nil {
			return err
		}
	}
	return nil
}

func stageMetadataResourceEvent(tx *gorm.DB, event MetadataResourceEvent, routes []metadataEventRoute, requireCapacity bool) error {
	if event.Change == "delete" {
		if pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications); pending != nil {
			pending.realtimeResets = append(pending.realtimeResets, realtimeReset{collectionID: event.CollectionID, recordID: event.RecordID, before: len(pending.realtimeSamples)})
			delete(pending.realtimePositions, realtimePoint{event.CollectionID, event.RecordID})
		}
	}
	if event.Change == "record" || event.Change == "record-sample" || event.Change == "delete" {
		if pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications); pending != nil {
			delete(pending.realtimeParents, realtimePoint{event.CollectionID, event.RecordID})
			if event.Change != "record-sample" {
				pending.writes = append(pending.writes, event.CollectionID)
			}
		}
	}
	wire := metadataEventWire{Origin: "metadata", CollectionID: event.CollectionID, RecordID: event.RecordID,
		SourceID: event.SourceID, StreamID: event.StreamID, VersionID: event.VersionID, EntryID: event.EntryID,
		ReceivedAt: time.UnixMilli(event.ReceivedAt).UTC(), Data: event.Data, Change: event.Change, Lineage: event.Lineage}
	for _, route := range routes {
		identity, err := json.Marshal([3]string{event.MessageID, event.CollectionID, route.topicID})
		if err != nil {
			return err
		}
		idHash := sha256.Sum256(identity)
		wire.MessageID, wire.MetadataTopicID = "metadata:"+hex.EncodeToString(idHash[:]), route.topicID
		raw, err := json.Marshal(wire)
		if err != nil || len(raw) > 1024*1024 {
			return ErrInvalidArgument
		}
		if err := stageResourceNotification(tx, ResourceEventNotification{
			Subject: route.subject, ID: wire.MessageID, Data: raw, ReceivedAt: wire.ReceivedAt,
		}, requireCapacity); err != nil {
			return err
		}
	}
	return nil
}
