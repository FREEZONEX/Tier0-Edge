package repo

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/gorm"
)

// FleetSampleReceipt is the existing per-event receipt, including the single
// event that actually originated a Sample. It never substitutes a batch hash
// for the individual delivery fingerprint.
type FleetSampleReceipt struct {
	EventID            string
	PayloadHash        string
	CommittedAt        int64
	SampleCollectionID *string
	SampleRecordID     *string
	SampleTime         *time.Time
}

func (FleetSampleReceipt) TableName() string { return "uns_collection_storage_receipt" }

// Separate namespaces keep split Sample and Record proofs from impersonating
// the original atomic receipt, which remains the legacy replay authority.
func FleetBatchSampleReceiptID(nodeID, eventID string) string {
	return nodeID + "/@sample/" + eventID
}

func FleetProjectedRecordEventID(eventID string) string {
	sum := sha256.Sum256([]byte("fleet-record-projection-v1/" + eventID))
	return hex.EncodeToString(sum[:])
}

func FleetProjectedRecordProofID(nodeID, eventID, collectionID, recordID string) string {
	return nodeID + "/@record/" + eventID + "/" + collectionID + "/" + recordID
}

// Keep the physical INSERT below PostgreSQL's 65535 bind parameter ceiling as
// the wire limit grows. Each receipt currently has six columns; COPY has no
// parameter-count limit. All INSERT parts still share the receiving transaction.
const fleetSampleReceiptInsertBatchSize = 4096

// InsertFleetSampleReceipts shares the Sample COPY connection and transaction.
// A receipt identity conflict aborts the batch; it must never hide a changed
// payload behind ON CONFLICT DO NOTHING.
func InsertFleetSampleReceipts(tx *gorm.DB, receipts []FleetSampleReceipt) error {
	if len(receipts) == 0 {
		return nil
	}
	connection, pinned := tx.Statement.Context.Value(sampleConnectionKey{}).(sampleConnection)
	if pinned && connection.tx == tx.Statement.ConnPool && len(receipts) > 1 {
		if err := tx.Exec("SAVEPOINT fleet_sample_receipt_copy").Error; err != nil {
			return err
		}
		err := connection.conn.Raw(func(driverConnection any) error {
			driver, ok := driverConnection.(*stdlib.Conn)
			if !ok {
				return fmt.Errorf("Fleet Sample receipt COPY requires the PostgreSQL pgx connection")
			}
			count, err := driver.Conn().CopyFrom(tx.Statement.Context, pgx.Identifier{"public", "uns_collection_storage_receipt"},
				[]string{"event_id", "payload_hash", "committed_at", "sample_collection_id", "sample_record_id", "sample_time"},
				pgx.CopyFromSlice(len(receipts), func(i int) ([]any, error) {
					r := receipts[i]
					return []any{r.EventID, r.PayloadHash, r.CommittedAt, r.SampleCollectionID, r.SampleRecordID, r.SampleTime}, nil
				}))
			if err == nil && count != int64(len(receipts)) {
				return fmt.Errorf("Fleet Sample receipt COPY inserted %d of %d rows", count, len(receipts))
			}
			return err
		})
		if err == nil {
			return tx.Exec("RELEASE SAVEPOINT fleet_sample_receipt_copy").Error
		}
		var pgError *pgconn.PgError
		if !errors.As(err, &pgError) || pgError.Code != "0A000" {
			return err
		}
		// COPY is unavailable when row-level security applies to the role.
		if err := tx.Exec("ROLLBACK TO SAVEPOINT fleet_sample_receipt_copy").Error; err != nil {
			return err
		}
		if err := tx.Exec("RELEASE SAVEPOINT fleet_sample_receipt_copy").Error; err != nil {
			return err
		}
	}
	return tx.CreateInBatches(&receipts, fleetSampleReceiptInsertBatchSize).Error
}

type FleetSampleProofInput struct {
	EventID    string         `json:"eventId"`
	Hash       string         `json:"hash"`
	RecordID   string         `json:"recordId"`
	SampleTime time.Time      `json:"sampleTime"`
	Quality    string         `json:"quality"`
	Sample     map[string]any `json:"sample"`
}

// FleetSampleProofs compares the actual stored point and exact event receipt
// after both have been written, under the receiving transaction's Record locks.
// Existing keys with different data or quality never acquire retention proof.
func FleetSampleProofs(tx *gorm.DB, collectionID string, expected []FleetSampleProofInput) (map[string]string, error) {
	proofs := make(map[string]string, len(expected))
	if len(expected) == 0 {
		return proofs, nil
	}
	payload, err := json.Marshal(expected)
	if err != nil {
		return nil, err
	}
	var rows []struct{ EventID, Hash string }
	err = tx.Raw(`SELECT expected."eventId" AS event_id,expected.hash
 FROM jsonb_to_recordset(?::jsonb) AS expected(
  "eventId" text,hash text,"recordId" text,"sampleTime" timestamptz,quality text,sample jsonb)
 JOIN public.uns_collection_storage_receipt receipt
  ON receipt.event_id=expected."eventId" AND receipt.payload_hash=expected.hash
 JOIN public.uns_sample sample
  ON sample.collection_id=? AND sample.record_id=expected."recordId" AND sample.time=expected."sampleTime"
 WHERE sample.quality=expected.quality AND sample.data=expected.sample`, string(payload), collectionID).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		proofs[row.EventID] = row.Hash
	}
	return proofs, nil
}
