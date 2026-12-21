package repo

import (
	"encoding/json"
	"time"

	"gorm.io/gorm"
)

// PrepareUnsSampleWrites must precede Meta/Record DML and record identity locks.
// A first Timescale chunk takes locks on its FK parents; taking its creation
// lock after updating those parents lets concurrent writers deadlock. Existing
// chunks retain parallel writes, and plain PostgreSQL needs no chunk gate.
func PrepareUnsSampleWrites(tx *gorm.DB, times ...time.Time) error {
	return prepareUnsSampleWrites(tx, false, 10000, times...)
}

// PrepareFleetSampleWrites has the same chunk ordering as ordinary writes, but
// a Center batch that waited for another batch's new chunk releases its now
// redundant table gate before locking and writing all of its parent Records.
func PrepareFleetSampleWrites(tx *gorm.DB, times ...time.Time) error {
	return prepareUnsSampleWrites(tx, true, MaxCollectionStorageSampleBatch, times...)
}

func PrepareIndependentSampleWrites(tx *gorm.DB, times ...time.Time) error {
	return prepareUnsSampleWrites(tx, true, 10000, times...)
}

func prepareUnsSampleWrites(tx *gorm.DB, releaseRedundantGate bool, maxItems int, times ...time.Time) error {
	if len(times) == 0 {
		return nil
	}
	if tx == nil || tx.Statement == nil || len(times) > maxItems {
		return ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return ErrInvalidArgument
	}
	first, last := times[0].UTC(), times[0].UTC()
	for _, stamp := range times {
		if stamp.UnixMilli() <= 0 || stamp.UnixMilli() > 253402300799999 {
			return ErrInvalidArgument
		}
		stamp = stamp.UTC()
		if stamp.Before(first) {
			first = stamp
		}
		if stamp.After(last) {
			last = stamp
		}
	}
	var enabled bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&enabled).Error; err != nil || !enabled {
		return err
	}
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM timescaledb_information.hypertables WHERE hypertable_schema='public' AND hypertable_name='uns_sample')`).Scan(&enabled).Error; err != nil || !enabled {
		return err
	}
	covered, err := sampleTimesCovered(tx, times, first, last)
	if err != nil || covered {
		return err
	}
	if !releaseRedundantGate {
		return tx.Exec(`LOCK TABLE public.uns_sample IN SHARE UPDATE EXCLUSIVE MODE`).Error
	}
	// Only a missing chunk needs a savepoint: after waiting for the table gate,
	// release it if the preceding writer already created every requested chunk.
	if err := tx.Exec("SAVEPOINT fleet_sample_chunk_gate").Error; err != nil {
		return err
	}
	if err := tx.Exec(`LOCK TABLE public.uns_sample IN SHARE UPDATE EXCLUSIVE MODE`).Error; err != nil {
		return err
	}
	covered, err = sampleTimesCovered(tx, times, first, last)
	if err != nil {
		return err
	}
	if covered {
		if err := tx.Exec("ROLLBACK TO SAVEPOINT fleet_sample_chunk_gate").Error; err != nil {
			return err
		}
	}
	return tx.Exec("RELEASE SAVEPOINT fleet_sample_chunk_gate").Error
}

func sampleTimesCovered(tx *gorm.DB, times []time.Time, first, last time.Time) (bool, error) {
	// Live batches usually fall inside one existing chunk. Preserve PostgreSQL's
	// timestamp conversion at chunk boundaries, including fractional microseconds.
	var covered bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM timescaledb_information.chunks
	 WHERE hypertable_schema='public' AND hypertable_name='uns_sample'
	 AND range_start<=?::timestamptz AND ?::timestamptz<range_end)`,
		first.Format(time.RFC3339Nano), last.Format(time.RFC3339Nano)).Scan(&covered).Error; err != nil || covered {
		return covered, err
	}
	if !first.Equal(last) {
		values := make([]string, len(times))
		for i, stamp := range times {
			values[i] = stamp.UTC().Format(time.RFC3339Nano)
		}
		raw, _ := json.Marshal(values)
		var missing bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM jsonb_array_elements_text(?::jsonb) AS wanted(stamp)
	 WHERE NOT EXISTS(SELECT 1 FROM timescaledb_information.chunks chunk
	 WHERE chunk.hypertable_schema='public' AND chunk.hypertable_name='uns_sample'
	 AND chunk.range_start<=wanted.stamp::timestamptz AND wanted.stamp::timestamptz<chunk.range_end))`, string(raw)).Scan(&missing).Error; err != nil || !missing {
			return !missing, err
		}
	}
	return false, nil
}
