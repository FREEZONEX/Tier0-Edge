package repo

import (
	"context"
	"errors"
	"sort"

	"backend/internal/streamexec"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ProgramSourceSampleClaim freezes the exact execution that produced a pure
// Sample result. The batch path rechecks these claims under the metadata gate.
type ProgramSourceSampleClaim struct {
	Run        StreamRun
	OwnerID    string
	Version    StreamVersion
	Deployment *CollectorDeployment `json:"-"`
}

func GuardProgramSourceSampleCommits(tx *gorm.DB, claims []ProgramSourceSampleClaim, orderedCollectors bool) error {
	if len(claims) < 2 || len(claims) > MaxProgramSourceSampleBatch {
		return ErrInvalidArgument
	}
	return guardProgramSourceClaims(tx, claims, orderedCollectors, true)
}

// A frozen collector batch has a separate ingress identity and cannot be
// admitted as a member Run. Recheck the same execution fences once.
func GuardProgramSourceBatch(tx *gorm.DB, claim ProgramSourceSampleClaim, orderedCollectors bool) error {
	// The active subscription has checked the exact script, resources and
	// bindings. Only the current worker can commit these accepted point writes.
	if p := claim.Deployment; p != nil && orderedCollectors {
		pool, err := tx.DB()
		run := claim.Run
		if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok || err != nil || pool != p.pool || !validProgramV2Execution(run) ||
			run.StreamID != p.stream || run.VersionID != p.version || run.SourceID != p.source || run.EntryID != "collect" || run.RolloutBindingIdentity != "" ||
			claim.Version.ID != p.version || claim.Version.StreamID != p.stream || !validProgramOwner(claim.OwnerID) {
			return ErrInvalidArgument
		}
		if err := guardProgramOwner(tx, claim.OwnerID); err != nil {
			return err
		}
		rows, err := p.identity(tx, true)
		if err != nil {
			return err
		}
		if rows != p.rows {
			return ErrConflict
		}
		return nil
	}
	return guardProgramSourceClaims(tx, []ProgramSourceSampleClaim{claim}, orderedCollectors, false)
}

// RecheckProgramSourceBatchOwner is used after GuardProgramSourceBatch has
// locked matching Source and Stream rows in the same transaction. The version
// row is not locked by that guard and must be read again for each envelope.
func RecheckProgramSourceBatchOwner(tx *gorm.DB, first, claim ProgramSourceSampleClaim) error {
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok || !validProgramV2Execution(claim.Run) ||
		claim.OwnerID != first.OwnerID || claim.Version != first.Version ||
		claim.Run.SourceID != first.Run.SourceID || claim.Run.StreamID != first.Run.StreamID ||
		claim.Run.VersionID != first.Run.VersionID || claim.Run.EntryID != first.Run.EntryID ||
		claim.Run.RolloutBindingIdentity != first.Run.RolloutBindingIdentity {
		return ErrInvalidArgument
	}
	if err := guardProgramOwner(tx, claim.OwnerID); err != nil {
		return err
	}
	version, err := NewSourceStreamRepo(tx).guardStandaloneProgramVersion(tx.Statement.Context, claim.Run.StreamID, claim.Run.VersionID)
	if err != nil {
		return err
	}
	if version != claim.Version {
		return ErrConflict
	}
	return nil
}

func WithProgramSourceDispatchFence(ctx context.Context, claim ProgramSourceSampleClaim, apply func(context.Context) error) error {
	if ctx == nil || apply == nil {
		return ErrInvalidArgument
	}
	return GetUnsConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Lock the two connection definitions in the same order as an editor.
		// The point subscription has validated the fixed UA resources already.
		// The callback still checks the live MQTT connection and topic.
		if claim.Deployment != nil {
			sources, err := claim.Version.Sources()
			if err != nil || len(sources) != 2 {
				return ErrInvalidArgument
			}
			if err := tx.Exec(`SELECT id FROM public.uns_meta WHERE kind='source' AND id IN (?,?)
                ORDER BY id::bigint FOR SHARE`, sourceKey(sources[0].SourceID), sourceKey(sources[1].SourceID)).Error; err != nil {
				return err
			}
		}
		if err := GuardProgramSourceBatch(tx, claim, true); err != nil {
			return err
		}
		return apply(WithUnsTransaction(ctx, tx))
	})
}

func guardProgramSourceClaims(tx *gorm.DB, claims []ProgramSourceSampleClaim, orderedCollectors, checkAdmission bool) error {
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	owner := claims[0].OwnerID
	if !validProgramOwner(owner) {
		return ErrInvalidArgument
	}
	if err := guardProgramOwner(tx, owner); err != nil {
		return err
	}
	sourceSet := make(map[int64]bool)
	collectionSet := make(map[string]bool)
	var streamIDs []int64
	var distinct []ProgramSourceSampleClaim
	var manifests []streamexec.ProgramManifest
	runIDs := make([]string, 0, len(claims))
	var versionKeys [][]any
	for i, claim := range claims {
		run, version := claim.Run, claim.Version
		if claim.OwnerID != owner || !validProgramV2Execution(run) || run.SourceID <= 0 ||
			version.ActivatedAt <= 0 || version.StreamID != run.StreamID || version.ID != run.VersionID ||
			i > 0 && run.StreamID < claims[i-1].Run.StreamID {
			return ErrInvalidArgument
		}
		runIDs = append(runIDs, run.ID)
		if i > 0 && claims[i-1].Run.StreamID == run.StreamID {
			previous := claims[i-1]
			if previous.Version != version || previous.Run.EntryID != run.EntryID || previous.Run.SourceID != run.SourceID {
				return ErrConflict
			}
			continue
		}
		manifest, err := version.ProgramV2Manifest()
		if err != nil {
			return err
		}
		bindings, err := version.ProgramV2Bindings()
		if err != nil {
			return err
		}
		sourceEvent := false
		for _, entry := range manifest.Entries {
			if entry.ID == run.EntryID {
				sourceEvent = entry.Kind == "source-event" && entry.Request == nil
			}
		}
		if !sourceEvent || len(bindings) != len(manifest.Topics) {
			return ErrInvalidArgument
		}
		for _, binding := range bindings {
			if binding.Reference.CollectionID == "" || binding.Reference.TopicID != "" || binding.Reference.Location == "cloud" || binding.CloudTarget != nil {
				return ErrInvalidArgument
			}
			collectionSet[binding.CollectionID] = true
		}
		for _, declared := range manifest.Sources {
			id, err := programStableID(declared.ID)
			if err != nil {
				return err
			}
			sourceSet[id] = true
		}
		manifests = append(manifests, manifest)
		distinct = append(distinct, claim)
		streamIDs = append(streamIDs, run.StreamID)
		versionKeys = append(versionKeys, []any{sourceKey(run.VersionID), sourceKey(run.StreamID)})
	}
	sourceIDs := make([]int64, 0, len(sourceSet))
	for id := range sourceSet {
		sourceIDs = append(sourceIDs, id)
	}
	sort.Slice(sourceIDs, func(i, j int) bool { return sourceIDs[i] < sourceIDs[j] })
	sources, err := lockProgramV2SourceRows(tx, 0, sourceIDs, "SHARE")
	if err != nil {
		return err
	}
	// Admission, configuration changes and other program writers take UPDATE.
	// Ordered local collector transactions never mutate the Stream projection.
	// They may share this fence because receipts serialize duplicate inputs.
	strength := "UPDATE"
	if orderedCollectors {
		strength = "SHARE"
	}
	var streams []Stream
	if err := tx.Clauses(clause.Locking{Strength: strength}).Select(collectorStreamColumns).Where("id IN ? AND deleted_at=0", streamIDs).Order("id").Find(&streams).Error; err != nil {
		return err
	}
	if len(streams) != len(streamIDs) {
		return ErrNotFound
	}
	r := NewSourceStreamRepo(tx)
	versions := make([]StreamVersion, 0, len(streamIDs))
	if len(distinct) == 1 {
		version, err := r.guardStandaloneProgramVersion(tx.Statement.Context, distinct[0].Run.StreamID, distinct[0].Run.VersionID)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		versions = append(versions, version)
	} else {
		rows, err := r.standaloneProgramVersions(tx.Statement.Context, versionKeys)
		if err != nil {
			return err
		}
		if len(rows) != len(streamIDs) {
			return ErrNotFound
		}
		for _, row := range rows {
			version, err := row.version()
			if err != nil {
				return err
			}
			versions = append(versions, version)
		}
	}
	for i, stream := range streams {
		claim := distinct[i]
		version := versions[i]
		if claim.Run.StreamID != stream.ID || version != claim.Version {
			return ErrConflict
		}
		if err := validateProgramV2ExecutionSources(version, manifests[i], sources); err != nil {
			return err
		}
		// The other claims for this Stream have the same version, entry and
		// Source, so they share this check under the same row lock.
		if err := validateProgramV2ExecutionTarget(claim.Run, stream, manifests[i], false); err != nil {
			return err
		}
	}
	// Read admission after taking the same Stream locks as the durable path.
	if checkAdmission {
		var count int64
		if err := tx.Model(&StreamRun{}).Where("id IN ?", runIDs).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrProgramSourceAdmitted
		}
	}
	ctx := tx.Statement.Context
	for id := range collectionSet {
		if _, err := NewUnsMetaRepo(tx).Get(ctx, id, false, "collection"); err != nil {
			return err
		}
	}
	return nil
}
