package repo

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"backend/internal/streamexec"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type StreamRolloutBinding struct {
	Identity           string `gorm:"primaryKey"`
	CenterID           string
	Actor              string
	TargetID           string
	Generation         string
	StreamID           int64
	VersionID          int64
	StagedRevision     int64
	SourceID           int64
	EntryID            string
	ResourceRef        string
	CollectionID       string
	TargetCollectionID string
	RecordID           string
	SampleField        string
	Active             bool
	ActivatedAt        int64
}

func (StreamRolloutBinding) TableName() string { return "public.uns_stream_rollout_binding" }

type streamRolloutBindingKey struct{}

func WithStreamRolloutBinding(ctx context.Context, binding StreamRolloutBinding) context.Context {
	return context.WithValue(ctx, streamRolloutBindingKey{}, binding)
}

func recordStreamRolloutBinding(ctx context.Context, tx *gorm.DB, stream Stream, manifest streamexec.ProgramManifest, targets []ProgramUNSBinding) error {
	binding, ok := ctx.Value(streamRolloutBindingKey{}).(StreamRolloutBinding)
	if !ok {
		return nil
	}
	intent, ok := ctx.Value(streamReleaseIntentKey{}).(streamReleaseIntentContext)
	if !ok {
		return ErrInvalidArgument
	}
	matched := false
	for _, entry := range manifest.Entries {
		if entry.ID == binding.EntryID && entry.Kind == "source-event" && entry.SourceID == strconv.FormatInt(binding.SourceID, 10) {
			for _, point := range entry.ResourceRefs {
				matched = matched || point == binding.ResourceRef
			}
		}
	}
	if !matched {
		return ErrInvalidArgument
	}
	if !slices.ContainsFunc(targets, func(target ProgramUNSBinding) bool {
		return target.CollectionID == binding.CollectionID && target.Reference.Location == "" &&
			target.CloudTarget == nil && target.Reference.Writable()
	}) {
		return ErrInvalidArgument
	}
	policy, err := CollectionStorage(tx, binding.CollectionID)
	if err != nil {
		return err
	}
	if policy.Mode == "local" || policy.CenterID != binding.CenterID || policy.TargetCollectionID != binding.TargetCollectionID {
		return ErrStorageDefinitionPending
	}
	binding.Identity, binding.StreamID = intent.identity, stream.ID
	binding.VersionID, binding.StagedRevision = stream.PendingVersion, stream.Revision
	return tx.Create(&binding).Error
}

func activateStreamRolloutBinding(tx *gorm.DB, stream Stream, stagedRevision int64, at int64) error {
	bindings := tx.Model(&StreamRolloutBinding{}).Where("stream_id = ?", stream.ID)
	if err := bindings.Session(&gorm.Session{}).Where("active").Update("active", false).Error; err != nil {
		return err
	}
	return bindings.Where("version_id = ? AND staged_revision = ?", stream.ActiveVersion, stagedRevision).
		Updates(map[string]any{"active": true, "activated_at": at}).Error
}

func (r *SourceStreamRepo) ActiveStreamRolloutBindings(ctx context.Context) (map[int64]StreamRolloutBinding, error) {
	var rows []StreamRolloutBinding
	if err := r.db.WithContext(ctx).Where("active").Find(&rows).Error; err != nil {
		return nil, err
	}
	bindings := make(map[int64]StreamRolloutBinding, len(rows))
	for _, row := range rows {
		bindings[row.StreamID] = row
	}
	return bindings, nil
}

type StreamRolloutInput struct {
	BindingIdentity string
	SourceID        int64
	ResourceRef     string
	ReceivedAt      int64
}

func (r StreamRun) RolloutInput() StreamRolloutInput {
	return StreamRolloutInput{BindingIdentity: r.RolloutBindingIdentity,
		SourceID: r.SourceID, ResourceRef: r.InputResourceRef, ReceivedAt: r.InputReceivedAt}
}

type StreamRolloutSample struct {
	BindingIdentity string `gorm:"primaryKey"`
	RunID           string
	Ordinal         int
	EventID         string
	SampleTime      int64
	InputReceivedAt int64
}

func (StreamRolloutSample) TableName() string { return "public.uns_stream_rollout_sample" }

func (r *SourceStreamRepo) HasStreamRolloutSample(ctx context.Context, identity string) (bool, error) {
	var recorded bool
	err := r.db.WithContext(ctx).Raw("SELECT EXISTS (SELECT 1 FROM public.uns_stream_rollout_sample WHERE binding_identity=?)",
		identity).Scan(&recorded).Error
	return recorded, err
}

// RecordStreamRolloutSample uses the actual delivery captured in the current
// business transaction. The first committed candidate wins for this generation.
func RecordStreamRolloutSample(tx *gorm.DB, input StreamRolloutInput, sample StreamRolloutSample, streamID, versionID int64,
	entryID, recordID string, fields map[string]any, delivery CollectionStorageDelivery) error {
	if input.BindingIdentity == "" || input.ReceivedAt <= 0 || sample.SampleTime <= 0 || len(fields) == 0 {
		return nil
	}
	var binding StreamRolloutBinding
	err := tx.Where("identity = ? AND stream_id = ? AND version_id = ? AND source_id = ? AND entry_id = ? AND resource_ref = ?",
		input.BindingIdentity, streamID, versionID, input.SourceID, entryID, input.ResourceRef).Take(&binding).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if binding.ActivatedAt == 0 || input.ReceivedAt <= binding.ActivatedAt || binding.RecordID != recordID ||
		binding.CenterID != delivery.Policy.CenterID || binding.CollectionID != delivery.Policy.CollectionID ||
		binding.TargetCollectionID != delivery.Policy.TargetCollectionID || delivery.EventID == "" {
		return nil
	}
	if _, ok := fields[binding.SampleField]; !ok {
		return nil
	}
	sample.BindingIdentity, sample.EventID, sample.InputReceivedAt = binding.Identity, delivery.EventID, input.ReceivedAt
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&sample).Error
}

func (r *SourceStreamRepo) StreamRolloutEvidence(ctx context.Context, center, actor, target, generation string, streamID int64) (StreamRolloutBinding, StreamRolloutSample, error) {
	var binding StreamRolloutBinding
	var sample StreamRolloutSample
	db := r.db.WithContext(ctx)
	err := db.Where("center_id = ? AND actor = ? AND target_id = ? AND generation = ? AND stream_id = ?",
		center, actor, target, generation, streamID).Take(&binding).Error
	if err != nil {
		return binding, sample, err
	}
	err = db.Where("binding_identity = ?", binding.Identity).Take(&sample).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return binding, sample, err
}
