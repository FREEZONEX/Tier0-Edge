package repo

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/streamexec"
	"github.com/klauspost/compress/zstd"

	"gorm.io/gorm"
)

// ProgramSourceBatchKey identifies a frozen ingress batch at one execution target.
type ProgramSourceBatchKey struct {
	StreamID, VersionID int64
	EntryID, BatchID    string
}

func (k ProgramSourceBatchKey) valid() bool {
	return k.StreamID > 0 && k.VersionID > 0 && k.EntryID != "" && len(k.EntryID) <= 128 && (StreamRawExpiry(k.BatchID) > 0 || IsDurableRawMessageID(k.BatchID))
}

// A receipt and its Samples have committed, but replay still has to confirm
// its notifications before the RAW is acknowledged.
var ErrProgramSourceBatchNotificationPending = errors.New("source program batch notifications pending")

const batchReceiptTable = "public.uns_stream_batch_receipt"
const batchReceiptWhere = "batch_id=? AND stream_id=? AND version_id=? AND entry_id=?"

func (k ProgramSourceBatchKey) row(db *gorm.DB) *gorm.DB {
	return db.Table(batchReceiptTable).Where(batchReceiptWhere, k.BatchID, k.StreamID, k.VersionID, k.EntryID)
}

func canonicalDigest(value string) ([]byte, bool) {
	if len(value) != 64 {
		return nil, false
	}
	digest, err := hex.DecodeString(value)
	return digest, err == nil && strings.ToLower(value) == value
}

func ProgramSourceBatchCommitted(in any, key ProgramSourceBatchKey, fingerprint string) (bool, error) {
	digest, valid := canonicalDigest(fingerprint)
	if !key.valid() || !valid {
		return false, ErrInvalidArgument
	}
	var existing []byte
	err := key.row(GetUnsConn(in)).Select("fingerprint").Row().Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !bytes.Equal(existing, digest) {
		return false, ErrConflict
	}
	return true, nil
}

// ProgramSourceAnyBatchCommitted is a speculative group precheck. Callers must
// still reserve each fingerprint transactionally before writing Samples.
func ProgramSourceAnyBatchCommitted(in any, keys []ProgramSourceBatchKey) (bool, error) {
	if len(keys) == 0 || len(keys) > 16 {
		return false, ErrInvalidArgument
	}
	first := keys[0]
	ids := make([]string, 0, len(keys))
	for _, key := range keys {
		if !key.valid() || key.StreamID != first.StreamID || key.VersionID != first.VersionID || key.EntryID != first.EntryID {
			return false, ErrInvalidArgument
		}
		ids = append(ids, key.BatchID)
	}
	var found int
	err := GetUnsConn(in).Table(batchReceiptTable).
		Where("stream_id=? AND version_id=? AND entry_id=? AND batch_id IN ?", first.StreamID, first.VersionID, first.EntryID, ids).
		Select("1").Limit(1).Row().Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ReserveProgramSourceBatch records one input fingerprint, independent of
// speculative output. Only the transaction that inserts it may write Samples.
// Empty receipts fence discarded inputs whose dropped Runs are recorded separately.
func ReserveProgramSourceBatch(tx *gorm.DB, key ProgramSourceBatchKey, fingerprint string, receipts []ProgramSourceReceipt) (bool, error) {
	digest, valid := canonicalDigest(fingerprint)
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok || !valid || !key.valid() || len(receipts) > MaxProgramSourceSampleBatch {
		return false, ErrInvalidArgument
	}
	expiry := StreamRawExpiry(key.BatchID)
	durable := IsDurableRawMessageID(key.BatchID)
	now := time.Now().UnixMilli()
	if !durable && now >= expiry {
		return false, ErrProgramSourceCommitted
	}
	type member struct {
		id      []byte
		outcome int
	}
	members := make([]member, len(receipts))
	local, empty, writes := 0, 0, 0
	earliest := expiry
	for i, r := range receipts {
		d := r.Details
		id, ok := canonicalDigest(r.RunID)
		if !ok || !validProgramSourceCommitDetails(d) || d.VisibleRun ||
			d.StreamID != key.StreamID || d.VersionID != key.VersionID || d.EntryID != key.EntryID ||
			(durable && d.ReplayExpiresAt != 0) || (!durable && (d.ReplayExpiresAt <= 0 || d.ReplayExpiresAt > expiry)) {
			return false, ErrInvalidArgument
		}
		if d.ReplayExpiresAt < earliest {
			earliest = d.ReplayExpiresAt
		}
		outcome := d.WriteCount
		if d.LocalAcceptance {
			local++
			outcome = -1 - outcome
		} else {
			writes += outcome
			if outcome == 0 {
				empty++
			}
		}
		members[i] = member{id, outcome}
	}
	if !durable && now >= earliest {
		return false, ErrConflict // retry the envelope with its remaining live members
	}
	sort.Slice(members, func(i, j int) bool { return bytes.Compare(members[i].id, members[j].id) < 0 })
	ids := make([]byte, 0, 32*len(members))
	outcomes := make([]string, len(members))
	for i, m := range members {
		if i > 0 && bytes.Equal(m.id, members[i-1].id) {
			return false, ErrInvalidArgument
		}
		ids = append(ids, m.id...)
		outcomes[i] = strconv.Itoa(m.outcome)
	}
	q := tx.Exec(`INSERT INTO public.uns_stream_batch_receipt
		(batch_id,stream_id,version_id,entry_id,fingerprint,run_ids,outcomes,local_inputs,zero_outputs,committed_writes,created_at,replay_expires_at)
		VALUES(?,?,?,?,?,?,?::smallint[],?,?,?,?,?) ON CONFLICT DO NOTHING`, key.BatchID, key.StreamID, key.VersionID, key.EntryID, digest, ids,
		"{"+strings.Join(outcomes, ",")+"}", local, empty, writes, now, expiry)
	if q.Error != nil {
		return false, q.Error
	}
	if q.RowsAffected == 0 {
		found, err := ProgramSourceBatchCommitted(tx, key, fingerprint)
		if err == nil && !found {
			err = ErrConflict
		}
		return false, err
	}
	// A contended insert can complete after the ingress deadline.
	if !durable && time.Now().UnixMilli() >= earliest {
		return false, ErrConflict
	}
	return true, nil
}

// A normal batch stores one JSON array in its receipt. For large Topic fan-out,
// this non-JSON marker points to ordered parts, each within the publisher budget.
const batchNotificationPartsMarker = "parts"
const batchNotificationPartsTable = "public.uns_stream_batch_notification_part"

// Legacy arrays start with '['. A zero prefix identifies the compressed wire
// version without changing the message IDs, order or payload bytes inside it.
const batchNotificationZstd = "\x00evt1z"

// At most 4 MiB of event data expands to 5.34 MiB in base64. The remaining
// space covers 4,096 fixed-width hashed subjects, IDs and JSON object fields.
const maxBatchNotificationJSON = 2 * resourceNotificationMaxBytes

var batchNotificationEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20), zstd.WithEncoderLevel(zstd.SpeedFastest))
})
var batchNotificationDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxBatchNotificationJSON))
})

func encodeBatchNotifications(messages []ResourceEventNotification) ([]byte, error) {
	raw, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxBatchNotificationJSON {
		return nil, ErrInvalidArgument
	}
	// Small manifests already fit a PostgreSQL tuple.
	if len(raw) < 2048 {
		return raw, nil
	}
	encoder, err := batchNotificationEncoder()
	if err != nil {
		return nil, err
	}
	packed := encoder.EncodeAll(raw, []byte(batchNotificationZstd))
	if len(packed) >= len(raw) {
		return raw, nil
	}
	return packed, nil
}

func decodeBatchNotifications(data []byte) ([]ResourceEventNotification, error) {
	if len(data) > maxBatchNotificationJSON {
		return nil, ErrInvalidArgument
	}
	if bytes.HasPrefix(data, []byte(batchNotificationZstd)) {
		decoder, err := batchNotificationDecoder()
		if err != nil {
			return nil, err
		}
		data, err = decoder.DecodeAll(data[len(batchNotificationZstd):], nil)
		if err != nil {
			return nil, err
		}
	}
	var messages []ResourceEventNotification
	err := json.Unmarshal(data, &messages)
	return messages, err
}

type batchNotifications struct {
	key          ProgramSourceBatchKey
	messages     []ResourceEventNotification
	bytes, parts int
}

func (b *batchNotifications) add(tx *gorm.DB, message ResourceEventNotification) error {
	if len(b.messages) > 0 && (len(b.messages) >= resourceNotificationMaxCount || b.bytes+len(message.Data) > resourceNotificationMaxBytes) {
		if err := b.savePart(tx); err != nil {
			return err
		}
	}
	b.messages = append(b.messages, message)
	b.bytes += len(message.Data)
	return nil
}

func (b *batchNotifications) savePart(tx *gorm.DB) error {
	data, err := encodeBatchNotifications(b.messages)
	if err != nil {
		return err
	}
	b.parts++
	err = tx.Exec("INSERT INTO "+batchNotificationPartsTable+" (batch_id, stream_id, version_id, entry_id, part, events) VALUES (?,?,?,?,?,?)",
		b.key.BatchID, b.key.StreamID, b.key.VersionID, b.key.EntryID, b.parts, data).Error
	b.messages, b.bytes = nil, 0
	return err
}

// Preserve only the notifications actually staged by this batch. Other writes
// in an enclosing transaction retain their own post-commit notification scope.
func WithProgramSourceBatchNotifications(tx *gorm.DB, key ProgramSourceBatchKey, write func(*gorm.DB) error) error {
	pending, _ := tx.Statement.Context.Value(resourceNotificationsKey{}).(*resourceNotifications)
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok || !key.valid() || pending == nil || pending.batch != nil || write == nil {
		return ErrInvalidArgument
	}
	batch := &batchNotifications{key: key}
	pending.batch = batch
	defer func() { pending.batch = nil }()
	if err := write(tx); err != nil || len(batch.messages) == 0 {
		return err
	}
	var data []byte
	if batch.parts == 0 {
		var err error
		data, err = encodeBatchNotifications(batch.messages)
		if err != nil {
			return err
		}
	} else {
		if err := batch.savePart(tx); err != nil {
			return err
		}
		data = []byte(batchNotificationPartsMarker)
	}
	q := key.row(tx).UpdateColumn("pending_events", data)
	if q.Error != nil {
		return q.Error
	}
	if q.RowsAffected != 1 {
		return ErrNotFound
	}
	return nil
}

// FlushProgramSourceBatchNotifications confirms publication before the RAW can
// be acknowledged. A retry uses the original subjects, payloads and message IDs.
func FlushProgramSourceBatchNotifications(ctx context.Context, key ProgramSourceBatchKey) error {
	if !key.valid() {
		return ErrInvalidArgument
	}
	db := GetUnsConn(ctx)
	for {
		var deliveryErr error
		more := false
		err := db.Transaction(func(tx *gorm.DB) error {
			var data []byte
			err := tx.Raw("SELECT pending_events FROM "+batchReceiptTable+" WHERE "+batchReceiptWhere+" FOR UPDATE", key.BatchID, key.StreamID, key.VersionID, key.EntryID).Row().Scan(&data)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil || len(data) == 0 {
				return err
			}
			part := 0
			if bytes.Equal(data, []byte(batchNotificationPartsMarker)) {
				err = tx.Raw("SELECT part,events FROM "+batchNotificationPartsTable+" WHERE "+batchReceiptWhere+" ORDER BY part LIMIT 1", key.BatchID, key.StreamID, key.VersionID, key.EntryID).Row().Scan(&part, &data)
				if errors.Is(err, sql.ErrNoRows) {
					return key.row(tx).UpdateColumn("pending_events", nil).Error
				}
				if err != nil {
					return err
				}
			}
			messages, err := decodeBatchNotifications(data)
			if err != nil {
				return err
			}
			remaining, err := publishBatchNotifications(ctx, db, messages)
			deliveryErr = err
			if len(remaining) == len(messages) {
				return nil
			}
			data = nil
			if len(remaining) > 0 {
				data, err = encodeBatchNotifications(remaining)
				if err != nil {
					return err
				}
			}
			if part == 0 {
				return key.row(tx).UpdateColumn("pending_events", data).Error
			}
			where := tx.Table(batchNotificationPartsTable).Where(batchReceiptWhere, key.BatchID, key.StreamID, key.VersionID, key.EntryID).Where("part=?", part)
			if len(remaining) > 0 {
				return where.UpdateColumn("events", data).Error
			}
			more = true
			return where.Delete(nil).Error
		})
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return err
			}
			return errors.Join(ErrProgramSourceBatchNotificationPending, err)
		}
		if deliveryErr != nil {
			return errors.Join(ErrProgramSourceBatchNotificationPending, deliveryErr)
		}
		if !more {
			return nil
		}
	}
}

func publishBatchNotifications(ctx context.Context, db *gorm.DB, messages []ResourceEventNotification) ([]ResourceEventNotification, error) {
	transport, _ := db.Config.Plugins["uns-direct-resource-events"].(*resourceEventTransport)
	if transport == nil {
		return messages, errors.New("collector batch notification transport unavailable")
	}
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	results := transport.publisher.Load().(ResourceEventBatchPublisher)(WithCollectorNotificationCapacity(bounded), messages)
	streamexec.ObservePhase(ctx, "notification-confirm", start, len(messages))
	if len(results) != len(messages) {
		return messages, ErrConflict
	}
	var deliveryErr error
	remaining := messages[:0]
	for i, err := range results {
		if err != nil {
			if deliveryErr == nil {
				deliveryErr = err
			}
			remaining = append(remaining, messages[i])
		}
	}
	return remaining, deliveryErr
}
