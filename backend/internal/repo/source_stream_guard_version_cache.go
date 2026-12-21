package repo

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"
)

type guardVersionCacheKey struct {
	pool                *sql.DB
	streamID, versionID int64
}

type guardVersionStamp struct {
	databaseOID                      uint32
	serverStart                      time.Time
	parentTuple, parentTransaction   string
	versionTuple, versionTransaction string
}

type guardVersionCacheEntry struct {
	stamp   guardVersionStamp
	version StreamVersion
	size    int
}

var guardVersionCache = struct {
	sync.Mutex
	entries map[guardVersionCacheKey]guardVersionCacheEntry
	order   []guardVersionCacheKey
	bytes   int
}{entries: make(map[guardVersionCacheKey]guardVersionCacheEntry)}

func guardVersionRowStamp(ctx context.Context, db *gorm.DB, streamID, versionID int64) (guardVersionStamp, error) {
	var stamp guardVersionStamp
	err := db.WithContext(ctx).Raw(`SELECT (SELECT oid FROM pg_database WHERE datname=current_database()), pg_postmaster_start_time(),
		stream_parent.ctid::text, stream_parent.xmin::text, deployment.ctid::text, deployment.xmin::text
		FROM public.uns_meta AS stream_parent JOIN public.uns_meta AS deployment
		ON deployment.kind='source_plan' AND deployment.id=?
		WHERE stream_parent.kind='stream' AND stream_parent.id=?`, sourceKey(versionID), sourceKey(streamID)).Row().Scan(
		&stamp.databaseOID, &stamp.serverStart, &stamp.parentTuple, &stamp.parentTransaction, &stamp.versionTuple, &stamp.versionTransaction)
	return stamp, err
}

const guardVersionMinBytes = 64 << 10

// Cache only the already-validated immutable version. Every hit checks both row
// identities, the database and server lifetime in the caller's read context.
func (r *SourceStreamRepo) guardStandaloneProgramVersion(ctx context.Context, streamID, versionID int64) (StreamVersion, error) {
	pool, err := r.db.DB()
	if err != nil || pool == nil {
		return r.standaloneProgramVersion(ctx, streamID, versionID)
	}
	stamp, err := guardVersionRowStamp(ctx, r.db, streamID, versionID)
	if err != nil {
		return r.standaloneProgramVersion(ctx, streamID, versionID)
	}
	key := guardVersionCacheKey{pool: pool, streamID: streamID, versionID: versionID}
	cache := &guardVersionCache
	cache.Lock()
	entry, found := cache.entries[key]
	cache.Unlock()
	if found && entry.stamp == stamp {
		return entry.version, nil
	}
	version, err := r.standaloneProgramVersion(ctx, streamID, versionID)
	if err != nil {
		return version, err
	}
	size := len(version.Document) + len(version.ProgramManifest) + len(version.SourceManifest)
	if size < guardVersionMinBytes || size > 8<<20 {
		return version, nil
	}
	again, err := guardVersionRowStamp(ctx, r.db, streamID, versionID)
	if err != nil || again != stamp {
		return r.standaloneProgramVersion(ctx, streamID, versionID)
	}
	cache.Lock()
	defer cache.Unlock()
	if old, ok := cache.entries[key]; ok {
		cache.bytes -= old.size
		cache.order = slices.DeleteFunc(cache.order, func(item guardVersionCacheKey) bool { return item == key })
		delete(cache.entries, key)
	}
	const maxBytes = 32 << 20
	for len(cache.order) >= 16 || cache.bytes+size > maxBytes {
		oldest := cache.order[0]
		cache.order = cache.order[1:]
		cache.bytes -= cache.entries[oldest].size
		delete(cache.entries, oldest)
	}
	cache.entries[key] = guardVersionCacheEntry{stamp: stamp, version: version, size: size}
	cache.order = append(cache.order, key)
	cache.bytes += size
	return version, nil
}

// CollectorVersion reuses the validated immutable deployment. Storage and
// dispatch still recheck its identity and all live grants under their fences.
func (r *SourceStreamRepo) CollectorVersion(ctx context.Context, streamID, versionID int64) (StreamVersion, error) {
	version, err := r.guardStandaloneProgramVersion(ctx, streamID, versionID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return r.Version(ctx, streamID, versionID)
	}
	return version, err
}

const collectorStreamColumns = "id, source_id, model, status, active_version"

// CollectorStream deliberately leaves the draft and manifest out. They can
// contain a complete point table and are never executed by a collector.
func (r *SourceStreamRepo) CollectorStream(ctx context.Context, id int64) (Stream, error) {
	var stream Stream
	err := r.db.WithContext(ctx).Select(collectorStreamColumns).Where("id=? AND deleted_at=0", id).Take(&stream).Error
	return stream, err
}

// CollectorDeployment identifies an already validated, fixed point mapping.
// It exists only in memory. RAW cannot supply a deployment or an authorization.
type CollectorDeployment struct {
	pool                    *sql.DB
	source, stream, version int64
	rows                    string
}

// PinCollectorDeployment runs in the same repeatable-read snapshot as Plans.
// A direct call outside that snapshot must use normal replay validation.
func (r *SourceStreamRepo) PinCollectorDeployment(ctx context.Context, source, stream, version int64) (*CollectorDeployment, error) {
	if ctx.Value(planSnapshotKey{}) == nil {
		return nil, nil
	}
	pool, err := r.db.DB()
	if err != nil || pool == nil {
		return nil, nil
	}
	p := &CollectorDeployment{pool: pool, source: source, stream: stream, version: version}
	p.rows, err = p.identity(r.db.WithContext(ctx), false)
	return p, err
}

// Never read or lock source_state here. Connection and Stream mutations still
// serialize with commit. A changed definition must be admitted again.
func (p *CollectorDeployment) identity(tx *gorm.DB, lock bool) (string, error) {
	query := `SELECT concat_ws('/',(SELECT oid FROM pg_database WHERE datname=current_database()),pg_postmaster_start_time(),
		s.xmin,s.ctid,w.xmin,w.ctid,v.xmin,v.ctid)
		FROM public.uns_meta s,public.uns_meta w,public.uns_meta v
		WHERE s.kind='source' AND s.id=? AND w.kind='stream' AND w.id=? AND v.kind='source_plan' AND v.id=?`
	if lock {
		query += " FOR SHARE OF s,w"
	}
	var rows string
	err := tx.Raw(query, sourceKey(p.source), sourceKey(p.stream), sourceKey(p.version)).Row().Scan(&rows)
	return rows, err
}
