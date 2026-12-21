package repo

import (
	"context"
	"encoding/hex"
	"time"

	"gorm.io/gorm"
)

type streamReleaseIntentKey struct{}

type streamReleaseIntentContext struct {
	identity string
	digest   string
}

// WithStreamReleaseIntent associates an already admitted native request with
// the stage write. Only caller identity and the request digest are retained.
func WithStreamReleaseIntent(ctx context.Context, identity, digest string) context.Context {
	return context.WithValue(ctx, streamReleaseIntentKey{}, streamReleaseIntentContext{identity, digest})
}

type StreamReleaseIntent struct {
	Identity          string `gorm:"primaryKey" json:"-"`
	Digest            string `json:"-"`
	StreamID          int64  `json:"streamId,string"`
	VersionID         int64  `json:"versionId,string"`
	StagedRevision    int64  `json:"stagedRevision"`
	StagedAt          int64  `json:"stagedAt"`
	ActivatedRevision int64  `json:"activatedRevision,omitempty"`
	ActivatedAt       int64  `json:"activatedAt,omitempty"`
}

func (StreamReleaseIntent) TableName() string { return "public.uns_stream_release_intent" }

func recordStreamReleaseStage(ctx context.Context, tx *gorm.DB, stream Stream) error {
	intent, ok := ctx.Value(streamReleaseIntentKey{}).(streamReleaseIntentContext)
	if !ok {
		return nil
	}
	validHash := func(value string) bool {
		decoded, err := hex.DecodeString(value)
		return err == nil && len(decoded) == 32
	}
	if !validHash(intent.identity) || !validHash(intent.digest) {
		return ErrInvalidArgument
	}
	return tx.Create(&StreamReleaseIntent{
		Identity: intent.identity, Digest: intent.digest,
		StreamID: stream.ID, VersionID: stream.PendingVersion,
		StagedRevision: stream.Revision, StagedAt: stream.UpdatedAt,
	}).Error
}

func recordStreamReleaseActivation(tx *gorm.DB, stream Stream, stagedRevision int64, at time.Time) error {
	return tx.Model(&StreamReleaseIntent{}).
		Where("stream_id = ? AND version_id = ? AND staged_revision = ? AND activated_at = 0", stream.ID, stream.ActiveVersion, stagedRevision).
		Updates(map[string]any{"activated_revision": stream.Revision, "activated_at": at.UnixMilli()}).Error
}

type StreamReleaseStatus struct {
	StreamReleaseIntent
	State                string `gorm:"-" json:"state"`
	CurrentRevision      int64  `json:"currentRevision,omitempty"`
	CurrentActiveVersion int64  `json:"currentActiveVersion,string"`
	PendingVersion       int64  `json:"-"`
}

func (r *SourceStreamRepo) StreamReleaseStatus(ctx context.Context, streamID int64, identity string) (StreamReleaseStatus, error) {
	var result StreamReleaseStatus
	// Read the intent and projection in a single statement. Otherwise a fresh
	// activation can appear superseded when the two reads see different commits.
	err := r.db.WithContext(ctx).Table("public.uns_stream_release_intent AS intent").
		Select("intent.*, COALESCE(stream.revision, 0) AS current_revision, COALESCE(stream.active_version, 0) AS current_active_version, COALESCE(stream.pending_version, 0) AS pending_version").
		Joins("LEFT JOIN public.program_stream_projection AS stream ON stream.id = intent.stream_id AND stream.deleted_at = 0").
		Where("intent.identity = ? AND intent.stream_id = ?", identity, streamID).Take(&result).Error
	if err != nil {
		return result, err
	}
	switch {
	case result.ActivatedRevision != 0:
		result.State = "activated"
	case result.CurrentRevision == result.StagedRevision && result.PendingVersion == result.VersionID:
		result.State = "pending"
	default:
		result.State = "superseded"
	}
	return result, nil
}
