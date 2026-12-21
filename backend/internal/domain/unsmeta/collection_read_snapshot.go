package unsmeta

import (
	"context"

	"backend/internal/repo"

	"gorm.io/gorm"
)

const collectionReadSnapshotMaxBytes = 4 << 20

type collectionReadSnapshotKey struct{}

type collectionReadKey struct {
	id              string
	includeRecycled bool
}

type collectionReadSnapshot struct {
	connection gorm.ConnPool
	entries    map[collectionReadKey]Document
	bytes      int
}

// WithCollectionReadSnapshot is for a newly opened read-only repeatable-read
// transaction. Reusing definitions does not authorize collection reads.
func WithCollectionReadSnapshot(ctx context.Context, tx *gorm.DB) context.Context {
	return context.WithValue(ctx, collectionReadSnapshotKey{}, &collectionReadSnapshot{
		connection: tx.Statement.ConnPool,
		entries:    make(map[collectionReadKey]Document),
	})
}

func readCollectionSnapshot(ctx context.Context) *collectionReadSnapshot {
	snapshot, _ := ctx.Value(collectionReadSnapshotKey{}).(*collectionReadSnapshot)
	if snapshot == nil {
		return nil
	}
	db := repo.GetUnsConn(ctx)
	if db == nil || db.Error != nil || db.Statement == nil || db.Statement.ConnPool != snapshot.connection {
		return nil
	}
	return snapshot
}

func readDefinitionInSnapshot(ctx context.Context, id string, includeRecycled bool) (Document, error) {
	snapshot := readCollectionSnapshot(ctx)
	key := collectionReadKey{id: id, includeRecycled: includeRecycled}
	if snapshot != nil {
		if doc, found := snapshot.entries[key]; found {
			return doc, nil
		}
	}
	load := collection
	if includeRecycled {
		load = readCollection
	}
	row, doc, err := load(ctx, ctx, id)
	if err == nil && snapshot != nil && len(row.Data) <= collectionReadSnapshotMaxBytes-snapshot.bytes {
		snapshot.entries[key] = doc
		snapshot.bytes += len(row.Data)
	}
	return doc, err
}
