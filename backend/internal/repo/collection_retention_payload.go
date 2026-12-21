package repo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"sort"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

const EdgeRetainedPayloadDigestKey = "retainedPayloadDigest"
const EdgeRetainedPayloadDigestV2Key = "retainedPayloadDigestV2"

// EdgeRetainedPayloadDigest preserves the legacy digest for compatibility with
// payloads compacted before exact numeric comparison was introduced.
func EdgeRetainedPayloadDigest(value any) (string, error) {
	encoded, err := json.Marshal(normalizeEdgeRetentionNumbers(value))
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// EdgeRetainedPayloadDigestV2 preserves exact JSON numeric equality across compaction.
func EdgeRetainedPayloadDigestV2(raw []byte) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", errors.New("invalid trailing JSON")
	}
	canonical, err := canonicalRetentionValue(value)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

func canonicalRetentionValue(value any) (any, error) {
	switch typed := value.(type) {
	case nil:
		return []any{"null"}, nil
	case bool:
		return []any{"bool", typed}, nil
	case string:
		return []any{"string", typed}, nil
	case json.Number:
		literal := string(typed)
		if len(literal) > 256*1024 {
			return nil, ErrInvalidArgument
		}
		if i := strings.IndexAny(literal, "eE"); i >= 0 {
			exponent, err := strconv.Atoi(literal[i+1:])
			if err != nil || exponent < -16383 || exponent > 131071 {
				return nil, ErrInvalidArgument
			}
		}
		number, ok := new(big.Rat).SetString(literal)
		if !ok {
			return nil, ErrInvalidArgument
		}
		return []any{"number", number.RatString()}, nil
	case []any:
		items := make([]any, len(typed))
		for i, item := range typed {
			canonical, err := canonicalRetentionValue(item)
			if err != nil {
				return nil, err
			}
			items[i] = canonical
		}
		return []any{"array", items}, nil
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		items := make([]any, 0, len(keys))
		for _, key := range keys {
			canonical, err := canonicalRetentionValue(typed[key])
			if err != nil {
				return nil, err
			}
			items = append(items, []any{key, canonical})
		}
		return []any{"object", items}, nil
	default:
		return nil, ErrInvalidArgument
	}
}

func normalizeEdgeRetentionNumbers(value any) any {
	switch typed := value.(type) {
	case float64:
		if typed == 0 {
			return float64(0)
		}
	case map[string]any:
		for key, item := range typed {
			typed[key] = normalizeEdgeRetentionNumbers(item)
		}
	case []any:
		for i, item := range typed {
			typed[i] = normalizeEdgeRetentionNumbers(item)
		}
	}
	return value
}

func CompactEdgeSampleStoragePayloads(tx *gorm.DB, eventIDs []string) error {
	if len(eventIDs) == 0 {
		return nil
	}
	var rows []struct {
		EventID string
		Payload json.RawMessage
	}
	if err := tx.Raw(`
		SELECT event_id,payload FROM public.uns_collection_storage_outbox
		WHERE event_id IN ? AND event_type=? AND status='done' AND jsonb_exists(payload,'value')
		ORDER BY id FOR UPDATE`, eventIDs, CollectionStorageEvent).Scan(&rows).Error; err != nil {
		return err
	}
	type compactedPayload struct {
		EventID string `json:"event_id"`
		Digest  string `json:"digest"`
		Exact   string `json:"exact"`
	}
	compacted := make([]compactedPayload, 0, len(rows))
	for _, row := range rows {
		exact, err := EdgeRetainedPayloadDigestV2(row.Payload)
		if err != nil {
			continue
		}
		var payload any
		if err := json.Unmarshal(row.Payload, &payload); err != nil {
			continue
		}
		digest, err := EdgeRetainedPayloadDigest(payload)
		if err != nil {
			return err
		}
		compacted = append(compacted, compactedPayload{EventID: row.EventID, Digest: digest, Exact: exact})
	}
	if len(compacted) == 0 {
		return nil
	}
	input, err := json.Marshal(compacted)
	if err != nil {
		return err
	}
	return tx.Exec(`
		UPDATE public.uns_collection_storage_outbox AS o
		SET payload=(o.payload-'value') || jsonb_build_object(?::text, ready.digest, ?::text, ready.exact)
		FROM jsonb_to_recordset(?::jsonb) AS ready(event_id text,digest text,exact text)
		WHERE o.event_id=ready.event_id AND o.event_type=? AND o.status='done'
		`, EdgeRetainedPayloadDigestKey, EdgeRetainedPayloadDigestV2Key, string(input), CollectionStorageEvent).Error
}
