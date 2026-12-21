package unsmeta

import (
	"context"

	"backend/internal/repo"
	"gorm.io/gorm"
)

type collectorGroupGuardKey struct{}

type collectorGroupGuard struct {
	claim *repo.ProgramSourceSampleClaim
}

type SealedCollectorGroupEntry struct {
	Key         repo.ProgramSourceBatchKey
	Fingerprint string
	Commits     []SourceSampleCommit
	AllowMirror bool
	Dispatch    func()
}

// CommitSealedCollectorGroup keeps each envelope's replay and notification
// identity while committing compatible, ordered envelopes atomically.
func CommitSealedCollectorGroup(ctx context.Context, entries []SealedCollectorGroupEntry) ([]bool, error) {
	return CommitSealedCollectorGroupWithDispatch(ctx, entries, nil)
}

func CommitSealedCollectorGroupWithDispatch(ctx context.Context, entries []SealedCollectorGroupEntry, afterDispatch func()) ([]bool, error) {
	independent, _ := ctx.Value(independentCollectorPartitionKey{}).(bool)
	if len(entries) == 0 || len(entries) > 16 || !independent || ctx.Value(sourceSampleOrderKey{}) != nil {
		return nil, ErrInvalid
	}
	db := repo.GetUnsConn(ctx)
	if db == nil || db.Statement == nil {
		return nil, ErrInvalid
	}
	if _, inside := db.Statement.ConnPool.(gorm.TxCommitter); inside {
		return nil, ErrInvalid
	}
	created := make([]bool, len(entries))
	prepared := make([]func(context.Context) error, len(entries))
	seen := make(map[repo.ProgramSourceBatchKey]bool, len(entries))
	total, writes := 0, 0
	for i, entry := range entries {
		if seen[entry.Key] || entry.Key.StreamID != entries[0].Key.StreamID || entry.Key.VersionID != entries[0].Key.VersionID || entry.Key.EntryID != entries[0].Key.EntryID {
			return nil, ErrInvalid
		}
		seen[entry.Key] = true
		total += len(entry.Commits)
		for _, commit := range entry.Commits {
			writes += len(commit.Batch.Writes)
		}
		if total > 8*repo.MaxProgramSourceSampleBatch || writes > 8*repo.MaxProgramSourceSampleBatch {
			return nil, ErrInvalid
		}
		var err error
		prepared[i], err = prepareSourceSampleCommit(entry.Commits, &collectorBatchReceipt{key: entry.Key, fingerprint: entry.Fingerprint, allowMirror: entry.AllowMirror, created: &created[i]})
		if err != nil {
			return nil, err
		}
	}
	err := repo.NewUnsMetaRepo(ctx).SampleWriteTransaction(ctx, func(tx *gorm.DB) error {
		txCtx := context.WithValue(repo.WithUnsTransaction(ctx, tx), collectorGroupGuardKey{}, &collectorGroupGuard{})
		for _, commit := range prepared {
			if err := commit(txCtx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i, entry := range entries {
		if created[i] && entry.Dispatch != nil {
			entry.Dispatch()
		}
	}
	if afterDispatch != nil {
		afterDispatch()
	}
	for _, entry := range entries {
		if err := PublishCommittedCollectorBatch(ctx, entry.Key, len(entry.Commits)); err != nil {
			return created, err
		}
	}
	return created, nil
}
