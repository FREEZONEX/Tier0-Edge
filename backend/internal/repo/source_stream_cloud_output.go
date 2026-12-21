package repo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"

	"backend/internal/unsref"
	"gorm.io/gorm"
)

const ProgramCloudOutputEvent = "stream.cloud-output.deliver"

// 发布时冻结，不包含密钥；换云或撤销授权不会改写历史投递的身份。
type ProgramCloudTarget struct {
	CenterID     string `json:"centerId"`
	NodeID       string `json:"nodeId"`
	CollectionID string `json:"collectionId"`
	// 仅保留旧冻结版本的序列化字段；不参与当前授权或目的地身份。
	GrantRevision int64 `json:"grantRevision,omitempty"`
}

var programCloudNode = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func (t ProgramCloudTarget) Valid() bool {
	return t.CenterID != "" && len(t.CenterID) <= 128 && programCloudNode.MatchString(t.NodeID) && unsref.ValidMetadataID(t.CollectionID)
}

type ProgramCloudDelivery struct {
	EventID string          `json:"eventId"`
	Mode    string          `json:"mode"`
	Value   json.RawMessage `json:"value"`
}

type ProgramCloudEnvelope struct {
	PayloadDigest string               `json:"payloadDigest,omitempty"`
	Target        ProgramCloudTarget   `json:"target"`
	RunID         string               `json:"runId"`
	StreamID      int64                `json:"streamId"`
	VersionID     int64                `json:"versionId"`
	Ordinal       int                  `json:"ordinal"`
	Delivery      ProgramCloudDelivery `json:"delivery"`
}

// 与输出受理和 checkpoint 共用事务，仅保存待投递载荷，不创建业务 Collection。
func EnqueueProgramCloudOutput(ctx context.Context, tx *gorm.DB, item ProgramCloudEnvelope) error {
	if !item.Target.Valid() || item.Delivery.EventID == "" || item.RunID == "" || item.StreamID <= 0 || item.VersionID <= 0 || item.Ordinal < 0 || !json.Valid(item.Delivery.Value) {
		return ErrInvalidArgument
	}
	item.Target.GrantRevision = 0
	item.PayloadDigest = ""
	raw, err := json.Marshal(item)
	if err != nil || len(item.Delivery.Value) > MaxCollectionStorageValueBytes {
		return ErrInvalidArgument
	}
	canonical, err := canonicalProgramJSON(raw)
	if err != nil {
		return ErrInvalidArgument
	}
	digest := sha256.Sum256(canonical)
	item.PayloadDigest = hex.EncodeToString(digest[:])
	raw, err = json.Marshal(item)
	if err != nil {
		return ErrInvalidArgument
	}
	store := NewStorageOutboxRepo(tx)
	old, err := store.GetOutboxEvent(ctx, item.Delivery.EventID)
	if err == nil {
		var accepted ProgramCloudEnvelope
		if old.EventType != ProgramCloudOutputEvent || json.Unmarshal(old.Payload, &accepted) != nil || accepted.PayloadDigest != item.PayloadDigest {
			return ErrConflict
		}
		return nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err := CheckCollectionStorageAdmission(tx, int64(len(raw))); err != nil {
		return err
	}
	group, err := json.Marshal([]any{"stream-output", item.Target.CenterID, item.Target.NodeID, item.Target.CollectionID})
	if err != nil {
		return err
	}
	key := sha256.Sum256(group)
	return store.EnqueueOutbox(ctx, OutboxEvent{EventID: item.Delivery.EventID, EventType: ProgramCloudOutputEvent, AggregateType: "stream-output", AggregateID: hex.EncodeToString(key[:]), Payload: raw})
}

func ProgramCloudOutputs(ctx context.Context, in any, runID string) ([]OutboxEvent, error) {
	var rows []OutboxEvent
	err := GetUnsConn(in).WithContext(ctx).Table("uns_collection_storage_outbox").Where("event_type='"+ProgramCloudOutputEvent+"' AND payload->>'runId'=?", runID).Order("id").Find(&rows).Error
	return rows, err
}
