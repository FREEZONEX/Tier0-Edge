package repo

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrProgramSourceCommitted = errors.New("source program already committed")
	ErrProgramSourceAdmitted  = errors.New("source program already admitted")
)

func validSourceCommitIdentity(runID, fingerprint string) bool {
	decoded, err := hex.DecodeString(fingerprint)
	return runID != "" && len(runID) <= 64 && err == nil && len(decoded) == 32 && fingerprint == hex.EncodeToString(decoded)
}

// Source receipts identify the accepted input, not a speculative output. Two
// pure evaluations may differ; only the transaction that reserves the input
// may publish business rows or advance its checkpoint.
func ProgramSourceCommitted(in any, runID, fingerprint string) (bool, error) {
	if !validSourceCommitIdentity(runID, fingerprint) {
		return false, ErrInvalidArgument
	}
	return programSourceCommitted(in, runID, fingerprint)
}

func programSourceCommitted(in any, runID, fingerprint string) (bool, error) {
	var receipt struct {
		Digest string `json:"digest"`
	}
	err := getIntegrationTask(GetUnsConn(in), "programSourceCommit", runID, &receipt)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if receipt.Digest != fingerprint {
		return false, ErrConflict
	}
	return true, nil
}

// Details identify pure commits without inventing a durable Run. Acceptance
// on behalf of a remote center must never claim that its targets committed.
type ProgramSourceCommitDetails struct {
	StreamID        int64  `json:"streamId"`
	VersionID       int64  `json:"versionId"`
	EntryID         string `json:"entryId"`
	WriteCount      int    `json:"writeCount"`
	InputReceivedAt int64  `json:"inputReceivedAt,omitempty"`
	LocalAcceptance bool   `json:"localAcceptance"`
	VisibleRun      bool   `json:"visibleRun,omitempty"`
	ReplayExpiresAt int64  `json:"replayExpiresAt,omitempty"`
}

// Bound the durable RAW window separately from each Sample insert statement.
const MaxProgramSourceSampleBatch = 1024

type ProgramSourceReceipt struct {
	RunID       string
	Fingerprint string
	Details     ProgramSourceCommitDetails
}

type programSourceReceiptPayload struct {
	Digest string `json:"digest"`
	ProgramSourceCommitDetails
}

func validProgramSourceReceipt(runID, fingerprint string, details ProgramSourceCommitDetails) bool {
	return validSourceCommitIdentity(runID, fingerprint) && validProgramSourceCommitDetails(details)
}

func validProgramSourceCommitDetails(details ProgramSourceCommitDetails) bool {
	return details.StreamID > 0 && details.VersionID > 0 && details.EntryID != "" && len(details.EntryID) <= 128 && details.WriteCount >= 0 && details.WriteCount <= 1000
}

func ReserveProgramSourceCommit(tx *gorm.DB, runID, fingerprint string, details ProgramSourceCommitDetails) (bool, error) {
	if !validProgramSourceReceipt(runID, fingerprint, details) {
		return false, ErrInvalidArgument
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return false, ErrInvalidArgument
	}
	if details.ReplayExpiresAt > 0 && details.ReplayExpiresAt <= time.Now().UnixMilli() {
		return false, ErrProgramSourceCommitted
	}
	payload := programSourceReceiptPayload{fingerprint, details}
	created, err := putIntegrationTask(tx, "programSourceCommit", runID, payload)
	// An insert can wait behind a conflicting receipt until after expiry and
	// reclamation. Return an error to roll back before exposing any effects.
	if err == nil && created && details.ReplayExpiresAt > 0 && details.ReplayExpiresAt <= time.Now().UnixMilli() {
		return false, ErrProgramSourceCommitted
	}
	if err != nil || created {
		return created, err
	}
	_, err = ProgramSourceCommitted(tx, runID, fingerprint)
	return false, err
}

// ReserveProgramSourceCommits returns the Run IDs that acquired a new receipt.
// The caller already holds the Stream locks through the business transaction.
func ReserveProgramSourceCommits(tx *gorm.DB, receipts []ProgramSourceReceipt) (map[string]bool, error) {
	const kind = "programSourceCommit"
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok || len(receipts) < 2 || len(receipts) > MaxProgramSourceSampleBatch {
		return nil, ErrInvalidArgument
	}
	rows := make([]integrationTaskRecord, 0, len(receipts))
	now := time.Now().UnixMilli()
	runByRowID := make(map[string]string, len(receipts))
	for _, receipt := range receipts {
		if !validProgramSourceReceipt(receipt.RunID, receipt.Fingerprint, receipt.Details) {
			return nil, ErrInvalidArgument
		}
		if expiry := receipt.Details.ReplayExpiresAt; expiry > 0 && expiry <= now {
			continue
		}
		row, err := newIntegrationTask(kind, receipt.RunID, programSourceReceiptPayload{receipt.Fingerprint, receipt.Details})
		if err != nil {
			return nil, err
		}
		if runByRowID[row.ID] != "" {
			return nil, ErrInvalidArgument
		}
		rows = append(rows, row)
		runByRowID[row.ID] = receipt.RunID
	}
	if len(rows) == 0 {
		return map[string]bool{}, nil
	}
	inserted, err := insertSourceReceipts(tx, rows)
	if err != nil {
		return nil, err
	}
	created := make(map[string]bool, len(inserted))
	for _, id := range inserted {
		created[runByRowID[id]] = true
	}
	finishedAt := time.Now().UnixMilli()
	var conflicts []string
	for _, receipt := range receipts {
		expiry := receipt.Details.ReplayExpiresAt
		if expiry > 0 && expiry <= now {
			continue
		}
		if created[receipt.RunID] {
			// A conflicting reservation can outlive its deadline while the INSERT waits.
			if expiry > 0 && expiry <= finishedAt {
				return nil, ErrConflict
			}
		} else {
			conflicts = append(conflicts, runtimeTaskID(kind, receipt.RunID))
		}
	}
	if len(conflicts) > 0 {
		var existing []integrationTaskRecord
		if err := taskQuery(tx, kind).Select("id,data").Where("id IN ?", conflicts).Find(&existing).Error; err != nil {
			return nil, err
		}
		if len(existing) != len(conflicts) {
			return nil, ErrConflict
		}
		fingerprints := make(map[string]string, len(receipts))
		for _, r := range receipts {
			fingerprints[r.RunID] = r.Fingerprint
		}
		for _, row := range existing {
			id := runByRowID[row.ID]
			var got struct {
				Digest string `json:"digest"`
			}
			if err := decodeIntegrationTask(row, kind, id, &got); err != nil {
				return nil, err
			}
			if got.Digest != fingerprints[id] {
				return nil, ErrConflict
			}
		}
	}
	return created, nil
}

func insertSourceReceipts(tx *gorm.DB, rows []integrationTaskRecord) ([]string, error) {
	const table = "uns_stream_commit_receipt"
	copied, err := copyProgramRows(tx, table, []string{"id", "data", "revision", "created_at", "updated_at"}, len(rows), func(i int) ([]any, error) {
		r := rows[i]
		return []any{r.ID, r.Data, r.Revision, r.CreatedAt, r.UpdatedAt}, nil
	}, func(name string) bool { return name == table+"_pkey" }, false)
	if err != nil {
		return nil, err
	}
	if copied {
		ids := make([]string, len(rows))
		for i, r := range rows {
			ids[i] = r.ID
		}
		return ids, nil
	}
	// Scan RETURNING directly: GORM's Create backfill into a full slice does
	// not identify which input rows were skipped by an ON CONFLICT clause.
	values := make([][]any, 0, len(rows))
	for _, row := range rows {
		values = append(values, []any{row.ID, string(row.Data), row.Revision, row.CreatedAt, row.UpdatedAt})
	}
	var inserted []string
	columns := []clause.Column{{Name: "id"}, {Name: "data"}, {Name: "revision"}, {Name: "created_at"}, {Name: "updated_at"}}
	if err := tx.Raw("INSERT INTO public.uns_stream_commit_receipt ? ON CONFLICT DO NOTHING RETURNING id",
		clause.Values{Columns: columns, Values: values}).Scan(&inserted).Error; err != nil {
		return nil, err
	}
	return inserted, nil
}

// The caller already owns the shared metadata gate. Keep owner -> Sources ->
// Stream ordering, then distinguish a previously admitted effectful execution.
// Both this path and durable admission hold the same Stream row through commit.
func (r *SourceStreamRepo) GuardProgramSourceCommit(ctx context.Context, run StreamRun, ownerID string, expected StreamVersion) error {
	tx := r.db.WithContext(ctx)
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok || !validProgramOwner(ownerID) || run.SourceID <= 0 {
		return ErrInvalidArgument
	}
	if err := guardProgramOwner(tx, ownerID); err != nil {
		return err
	}
	version, err := lockProgramV2Execution(tx, run, false)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(version, expected) {
		return ErrConflict
	}
	var count int64
	if err := tx.Model(&StreamRun{}).Where("id=?", run.ID).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return ErrProgramSourceAdmitted
	}
	manifest, err := version.ProgramV2Manifest()
	if err != nil {
		return err
	}
	sourceEvent := false
	for _, entry := range manifest.Entries {
		sourceEvent = sourceEvent || entry.ID == run.EntryID && entry.Kind == "source-event"
	}
	if !sourceEvent {
		return ErrInvalidArgument
	}
	bindings, err := version.ProgramV2Bindings()
	if err != nil {
		return err
	}
	return ValidateProgramV2Bindings(WithUnsTransaction(ctx, tx), manifest, bindings)
}
