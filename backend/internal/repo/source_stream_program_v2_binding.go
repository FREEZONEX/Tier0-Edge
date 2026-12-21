package repo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"

	"backend/internal/streamexec"
	"backend/internal/unsref"
)

// These are trusted deployment snapshots, not extra script-declared authority.
// They live inside the existing immutable version payload, never the draft SDK manifest.
type ProgramUNSBinding struct {
	Reference              streamexec.ProgramTopic `json:"reference"`
	CollectionID           string                  `json:"collectionId,omitempty"`
	CollectionDependencies []string                `json:"collectionDependencies,omitempty"`
	TopicBindingHash       string                  `json:"topicBindingHash,omitempty"`
	CloudTarget            *ProgramCloudTarget     `json:"cloudTarget,omitempty"`
}

func programBindingMetadata(ctx context.Context, id, kind string) (UnsMeta, error) {
	row, err := NewUnsMetaRepo(ctx).Get(ctx, id, true, kind)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return row, errors.Join(ErrStreamDependencyDeleted, err)
		}
		return row, err
	}
	if row.DeletedAt != 0 {
		return row, errors.Join(ErrStreamDependencyDeleted, ErrNotFound)
	}
	return row, nil
}

func FreezeProgramV2Bindings(ctx context.Context, manifest streamexec.ProgramManifest) ([]ProgramUNSBinding, error) {
	bindings := []ProgramUNSBinding{}
	seen := map[string]bool{}
	for _, ref := range manifest.Topics {
		if !ref.Valid() || seen[ref.Key()] {
			return nil, ErrInvalidArgument
		}
		seen[ref.Key()] = true
		if !ref.Canonical() {
			continue
		}
		item := ProgramUNSBinding{Reference: ref, CollectionID: ref.CollectionID}
		if ref.Location == "cloud" {
			bindings = append(bindings, item)
			continue
		}
		if ref.TopicID != "" {
			row, err := programBindingMetadata(ctx, ref.TopicID, "topic")
			if err != nil {
				return nil, err
			}
			var doc struct {
				ViewMode     string            `json:"viewMode"`
				CollectionID string            `json:"collectionId"`
				Fields       []json.RawMessage `json:"fields"`
			}
			if json.Unmarshal(row.Data, &doc) != nil {
				return nil, ErrInvalidArgument
			}
			if doc.ViewMode == "records" || doc.ViewMode == "" && doc.CollectionID != "" && len(doc.Fields) == 0 {
				if !unsref.ValidMetadataID(doc.CollectionID) || len(doc.Fields) != 0 {
					return nil, ErrInvalidArgument
				}
				item.CollectionID = doc.CollectionID
			} else if doc.ViewMode == "fields" || doc.ViewMode == "" && doc.CollectionID == "" && len(doc.Fields) > 0 {
				if ref.Writable() || doc.CollectionID != "" || len(doc.Fields) == 0 {
					return nil, ErrInvalidArgument
				}
				// Field views can be read, but there is no field-event fanout yet.
				for _, entry := range manifest.Entries {
					if entry.Kind != "uns-event" {
						continue
					}
					for _, id := range entry.TopicIDs {
						if id == ref.Key() {
							return nil, ErrInvalidArgument
						}
					}
				}
				dependencies := map[string]bool{}
				for _, raw := range doc.Fields {
					var field struct {
						CollectionID string `json:"collectionId"`
					}
					if json.Unmarshal(raw, &field) != nil || !unsref.ValidMetadataID(field.CollectionID) {
						return nil, ErrInvalidArgument
					}
					if _, err := programBindingMetadata(ctx, field.CollectionID, "collection"); err != nil {
						return nil, err
					}
					dependencies[field.CollectionID] = true
				}
				for id := range dependencies {
					item.CollectionDependencies = append(item.CollectionDependencies, id)
				}
				sort.Strings(item.CollectionDependencies)
			} else {
				return nil, ErrInvalidArgument
			}
			raw, _ := json.Marshal(doc)
			hash := sha256.Sum256(raw)
			item.TopicBindingHash = hex.EncodeToString(hash[:])
		}
		if item.CollectionID != "" {
			if _, err := programBindingMetadata(ctx, item.CollectionID, "collection"); err != nil {
				return nil, err
			}
		}
		bindings = append(bindings, item)
	}
	return bindings, nil
}

func (v StreamVersion) ProgramV2Bindings() ([]ProgramUNSBinding, error) {
	if v.ID > 0 && v.StreamID > 0 && len(v.ProgramManifest) >= 64<<10 {
		return cachedProgramV2Bindings(v)
	}
	return v.programV2BindingsUncached()
}

func (v StreamVersion) programV2BindingsUncached() ([]ProgramUNSBinding, error) {
	var object map[string]json.RawMessage
	if len(v.ProgramManifest) > streamexec.MaxProgramDataBytes || json.Unmarshal([]byte(v.ProgramManifest), &object) != nil {
		return nil, ErrInvalidArgument
	}
	items := []ProgramUNSBinding{}
	if raw := object["_unsBindings"]; len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&items) != nil || items == nil || decoder.Decode(new(any)) != io.EOF {
			return nil, ErrInvalidArgument
		}
	}
	manifest, err := v.ProgramV2Manifest()
	if err != nil {
		return nil, err
	}
	declared := map[string]streamexec.ProgramTopic{}
	for _, ref := range manifest.Topics {
		if ref.Canonical() {
			declared[ref.Key()] = ref
		}
	}
	if len(items) != len(declared) {
		return nil, ErrInvalidArgument
	}
	for _, item := range items {
		ref, ok := declared[item.Reference.Key()]
		if !ok || ref != item.Reference || !ref.Valid() || !ref.Canonical() {
			return nil, ErrInvalidArgument
		}
		delete(declared, ref.Key())
		if ref.Location == "cloud" {
			if item.CloudTarget == nil || !item.CloudTarget.Valid() || item.CloudTarget.CollectionID != ref.CollectionID {
				return nil, ErrInvalidArgument
			}
		} else if item.CloudTarget != nil {
			return nil, ErrInvalidArgument
		}
		seenCollections := map[string]bool{}
		for _, id := range item.CollectionDependencies {
			if !unsref.ValidMetadataID(id) || seenCollections[id] {
				return nil, ErrInvalidArgument
			}
			seenCollections[id] = true
		}
		if ref.CollectionID != "" {
			if item.CollectionID != ref.CollectionID || item.TopicBindingHash != "" || len(item.CollectionDependencies) != 0 {
				return nil, ErrInvalidArgument
			}
		} else {
			hash, err := hex.DecodeString(item.TopicBindingHash)
			if err != nil || len(hash) != sha256.Size || item.CollectionID != "" && !unsref.ValidMetadataID(item.CollectionID) || ref.Writable() && item.CollectionID == "" {
				return nil, ErrInvalidArgument
			}
		}
	}
	return items, nil
}

func ValidateProgramV2Bindings(ctx context.Context, manifest streamexec.ProgramManifest, bindings []ProgramUNSBinding) error {
	current, err := FreezeProgramV2Bindings(ctx, manifest)
	if err != nil {
		return err
	}
	if len(current) != len(bindings) {
		return ErrConflict
	}
	stored := append([]ProgramUNSBinding{}, bindings...)
	for i := range current {
		if current[i].Reference.Location == "cloud" {
			if stored[i].CloudTarget == nil || !stored[i].CloudTarget.Valid() || stored[i].CloudTarget.CollectionID != current[i].CollectionID {
				return ErrConflict
			}
			current[i].CloudTarget = stored[i].CloudTarget
		}
		// The dependency closure was added after immutable versions existed.
		// Empty means a legacy snapshot; its TopicBindingHash still proves the
		// frozen document while current metadata supplies the deletion guard.
		if len(stored[i].CollectionDependencies) == 0 {
			stored[i].CollectionDependencies = current[i].CollectionDependencies
		}
	}
	if !reflect.DeepEqual(current, stored) {
		return ErrConflict
	}
	return nil
}

func encodeProgramV2Bindings(manifest string, bindings []ProgramUNSBinding) (string, error) {
	if len(bindings) == 0 {
		return manifest, nil
	}
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(manifest), &object) != nil {
		return "", ErrInvalidArgument
	}
	raw, err := json.Marshal(bindings)
	if err != nil {
		return "", err
	}
	object["_unsBindings"] = raw
	raw, err = json.Marshal(object)
	if err != nil || len(raw) > streamexec.MaxProgramDataBytes {
		return "", ErrInvalidArgument
	}
	return string(raw), nil
}
