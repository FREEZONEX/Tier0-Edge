package appinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

const recycleBinAppMessage = "This App is in the Recycle Bin; restore it before updating"

func cloudPlanConflict(alias, reason string) error {
	return invalidRequest(fmt.Sprintf("Collection %s cannot be safely upgraded: %s; restore or reconcile the local definition and grants before retrying", alias, reason))
}

// cloudOwnedUpgradeDecision classifies a differing stored Collection definition
// against the previously installed declaration. It returns 1 with the merged
// document for a provenance-verified widening, or 2 for any unsafe change.
// Both preview and the in-transaction write path call this function so the
// user-visible plan and the actual mutation can never diverge.
func cloudOwnedUpgradeDecision(row repo.UnsMeta, old, doc unsmeta.Document, previous *CloudCollection, owner string) (int, *unsmeta.Document) {
	if previous == nil || previous.Retired || row.NativeOwnerApp != owner || row.DeletedAt != 0 || row.MountID != nil || row.NativeAppTrashRevision != 0 || old.PurgeJobID != "" || old.RecordSchema == nil || doc.RecordSchema == nil {
		return 2, nil
	}
	if !unsmeta.SchemaWidens(previous.RecordSchema, doc.RecordSchema) || !unsmeta.SchemaWidens(previous.RecordSchema, old.RecordSchema) {
		return 2, nil
	}
	// Strip retired paths/enums from the incoming declaration against the live
	// definition. Any surviving note means the package tried to resurrect a
	// retired path or enum value, which is a hard conflict.
	stripped, notes := unsmeta.SchemaStripRetired(doc.RecordSchema, old.RecordSchema, old.Retired)
	if len(notes) > 0 {
		return 2, nil
	}
	joined, conflicts := unsmeta.SchemaJoin(old.RecordSchema, stripped)
	if len(conflicts) > 0 {
		return 2, nil
	}
	merged := old
	if unsmeta.SchemaStructurallyEqual(old.RecordSchema, joined) {
		joined = old.RecordSchema
	}
	merged.RecordSchema = joined
	if !unsmeta.SchemaStructurallyEqual(old.SampleSchema, doc.SampleSchema) || old.Name != doc.Name || old.Description != doc.Description || old.ParentID != doc.ParentID {
		return 2, nil
	}
	merged.Indexes = append([]unsmeta.IndexSpec(nil), old.Indexes...)
	for _, required := range doc.Indexes {
		found := false
		for i, existing := range old.Indexes {
			if unsmeta.IndexDefinitionKey(existing) == unsmeta.IndexDefinitionKey(required) {
				// Zero means permanent retention, not the shortest lifetime.
				if required.ExpireAfterSeconds < existing.ExpireAfterSeconds ||
					(existing.ExpireAfterSeconds == 0 && required.ExpireAfterSeconds > 0) {
					return 2, nil
				}
				if required.ExpireAfterSeconds != existing.ExpireAfterSeconds {
					merged.Indexes[i] = required
				}
				found = true
				break
			}
		}
		if !found {
			if required.ExpireAfterSeconds > 0 {
				return 2, nil
			}
			merged.Indexes = append(merged.Indexes, required)
		}
	}
	if err := merged.Validate("collection"); err != nil {
		return 2, nil
	}
	return 1, &merged
}

// installedOwnedCollection returns the App-owned declaration with this stable
// source ID from the previously installed package manifest, or nil.
func installedOwnedCollection(appID string, installed *Bundle, collectionID string) *CloudCollection {
	if installed == nil || installed.CloudCollections == nil {
		return nil
	}
	for i := range installed.CloudCollections.Collections {
		c := &installed.CloudCollections.Collections[i]
		if c.CollectionID == collectionID && c.OwnedBySourceApp && c.OwnerAppID == installed.CloudCollections.Source.AppID && !c.Retired && cloudResourceID(appID, "collection", c.CollectionID) != "" {
			return c
		}
	}
	return nil
}

func cloudSchemaDetails(before, after *unsmeta.Schema, base string) []MetadataPlanChange {
	if unsmeta.SchemaStructurallyEqual(before, after) {
		return nil
	}
	brief := func(s *unsmeta.Schema) string {
		if s == nil {
			return "absent"
		}
		value := map[string]any{"type": s.Type}
		if s.Format != "" {
			value["format"] = s.Format
		}
		if s.Title != "" {
			value["title"] = s.Title
		}
		if s.Description != "" {
			value["description"] = s.Description
		}
		if s.Unit != "" {
			value["unit"] = s.Unit
		}
		if len(s.Required) > 0 {
			value["required"] = s.Required
		}
		if len(s.Properties) > 0 {
			keys := make([]string, 0, len(s.Properties))
			for key := range s.Properties {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			value["properties"] = keys
		}
		if s.AdditionalProperties != nil {
			value["additionalProperties"] = *s.AdditionalProperties
		}
		if s.Items != nil {
			value["items"] = s.Items
		}
		if len(s.Enum) > 0 {
			value["enum"] = s.Enum
		}
		if s.Minimum != nil {
			value["minimum"] = s.Minimum
		}
		if s.Maximum != nil {
			value["maximum"] = s.Maximum
		}
		raw, _ := json.Marshal(value)
		return string(raw)
	}
	if before != nil && after != nil && before.Type == after.Type && before.Type == "array" {
		beforeArray, afterArray := unsmeta.NormalizeSchema(before), unsmeta.NormalizeSchema(after)
		beforeArray.Items, afterArray.Items = nil, nil
		if reflect.DeepEqual(beforeArray, afterArray) {
			return cloudSchemaDetails(before.Items, after.Items, base+"[]")
		}
	}
	if before != nil && after != nil && before.Type == after.Type && before.Type == "object" {
		keys := map[string]bool{}
		for key := range before.Properties {
			keys[key] = true
		}
		for key := range after.Properties {
			keys[key] = true
		}
		ordered := make([]string, 0, len(keys))
		for key := range keys {
			ordered = append(ordered, key)
		}
		slices.Sort(ordered)
		var out []MetadataPlanChange
		// Preserve object-level constraint changes (for example required or
		// additionalProperties) alongside the per-property details below.
		beforeObject, afterObject := unsmeta.NormalizeSchema(before), unsmeta.NormalizeSchema(after)
		beforeObject.Properties, afterObject.Properties = nil, nil
		if !reflect.DeepEqual(beforeObject, afterObject) {
			out = append(out, MetadataPlanChange{Kind: "schema", Path: base, Before: brief(before), After: brief(after)})
		}
		for _, key := range ordered {
			var a, b *unsmeta.Schema
			if v, ok := before.Properties[key]; ok {
				copy := v
				a = &copy
			}
			if v, ok := after.Properties[key]; ok {
				copy := v
				b = &copy
			}
			out = append(out, cloudSchemaDetails(a, b, base+"."+key)...)
		}
		if len(out) == 0 {
			out = append(out, MetadataPlanChange{Kind: "schema", Path: base, Before: brief(before), After: brief(after)})
		}
		return out
	}
	return []MetadataPlanChange{{Kind: "schema", Path: base, Before: brief(before), After: brief(after)}}
}

func cloudPlanDetails(current, proposed unsmeta.Document) []MetadataPlanChange {
	out := cloudSchemaDetails(current.RecordSchema, proposed.RecordSchema, "recordSchema")
	if !unsmeta.SchemaStructurallyEqual(current.SampleSchema, proposed.SampleSchema) {
		out = append(out, cloudSchemaDetails(current.SampleSchema, proposed.SampleSchema, "sampleSchema")...)
	}
	if !unsmeta.SameIndexes(current.Indexes, proposed.Indexes) {
		before, _ := json.Marshal(current.Indexes)
		after, _ := json.Marshal(proposed.Indexes)
		out = append(out, MetadataPlanChange{Kind: "indexes", Path: "indexes", Before: string(before), After: string(after)})
	}
	return out
}

func cloudUpgradeChanges(current, proposed unsmeta.Document) []string {
	changes := []string{}
	if !unsmeta.SchemaStructurallyEqual(current.RecordSchema, proposed.RecordSchema) {
		changes = append(changes, "schema")
	}
	if !unsmeta.SchemaStructurallyEqual(current.SampleSchema, proposed.SampleSchema) {
		changes = append(changes, "sampleSchema")
	}
	if !unsmeta.SameIndexes(current.Indexes, proposed.Indexes) {
		changes = append(changes, "indexes")
	}
	if current.Name != proposed.Name {
		changes = append(changes, "name")
	}
	if current.Description != proposed.Description {
		changes = append(changes, "description")
	}
	if current.ParentID != proposed.ParentID {
		changes = append(changes, "directory")
	}
	slices.Sort(changes)
	return changes
}

// cloudCollectionDocumentEquivalent compares a stored Collection definition
// with a package declaration using semantic schema/index equality, ignoring
// required-array order, empty optional arrays and index ordering.
func cloudCollectionDocumentEquivalent(old, doc unsmeta.Document) bool {
	if !unsmeta.SameIndexes(old.Indexes, doc.Indexes) {
		return false
	}
	left, right := old, doc
	left.RecordSchema, right.RecordSchema = unsmeta.NormalizeSchema(left.RecordSchema), unsmeta.NormalizeSchema(right.RecordSchema)
	left.SampleSchema, right.SampleSchema = unsmeta.NormalizeSchema(left.SampleSchema), unsmeta.NormalizeSchema(right.SampleSchema)
	left.Indexes, right.Indexes = nil, nil
	return reflect.DeepEqual(left, right)
}

// cloudCollectionPlanDigest fences the preview to package content, installed
// release lineage, current App grants and every referenced metadata revision.
// It is called again from the UNS metadata transaction immediately before writes.
func cloudCollectionPlanDigest(ctx context.Context, appID, packageHash string, manifest *CloudCollections) (string, error) {
	state := struct {
		Package           string            `json:"package"`
		AppID             string            `json:"appId"`
		Manifest          *CloudCollections `json:"manifest"`
		AppRevision       int64             `json:"appRevision"`
		InstallRevision   int64             `json:"installRevision"`
		InstalledPackage  string            `json:"installedPackage"`
		InstalledManifest string            `json:"installedManifest"`
		Grants            []unsv2.Grant     `json:"grants"`
		Resources         map[string]string `json:"resources"`
		Seeds             map[string]string `json:"seeds"`
	}{Package: packageHash, AppID: appID, Manifest: manifest, Resources: map[string]string{}, Seeds: map[string]string{}}
	if row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, true, "app"); err == nil {
		state.AppRevision = row.Revision
		if row.DeletedAt != 0 || row.NativeAppTrashRevision != 0 {
			return "", invalidRequest(recycleBinAppMessage)
		}
		var app unsv2.AppData
		if err := unsv2.Decode(row.Data, &app); err != nil {
			return "", err
		}
		state.Grants = app.Collections
	} else if !errors.Is(err, repo.ErrNotFound) {
		return "", err
	}
	if install, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID); err == nil {
		state.InstallRevision = install.Revision
		state.InstalledPackage = install.PackageSHA256 + "/" + install.ReleaseID
		sum := sha256.Sum256(install.Manifest)
		state.InstalledManifest = hex.EncodeToString(sum[:])
	} else if !errors.Is(err, repo.ErrNotFound) {
		return "", err
	}
	if manifest != nil {
		ids := map[string]string{}
		ids[cloudResourceID(appID, "root-directory", "")] = "directory"
		for _, c := range manifest.Collections {
			id := cloudResourceID(appID, "collection", c.CollectionID)
			ids[id] = "collection"
			seed, e := json.Marshal(c.Records)
			if e != nil {
				return "", e
			}
			seedHash := sha256.Sum256(seed)
			state.Seeds[id] = hex.EncodeToString(seedHash[:])
			for i := range c.DirectoryPath {
				ids[cloudResourceID(appID, "directory", strings.Join(c.DirectoryPath[:i+1], "/"))] = "directory"
			}
		}
		for id, kind := range ids {
			row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, kind)
			if err == nil {
				canonical, e := json.Marshal(struct {
					ID, Kind     string
					Revision     int64
					DeletedAt    int64
					MountID      *string
					Owner, Alias string
					Trash        int64
					Data         json.RawMessage
				}{row.ID, row.Kind, row.Revision, row.DeletedAt, row.MountID, row.NativeOwnerApp, row.NativeAppAlias, row.NativeAppTrashRevision, row.Data})
				if e != nil {
					return "", e
				}
				sum := sha256.Sum256(canonical)
				state.Resources[id] = hex.EncodeToString(sum[:])
			} else if !errors.Is(err, repo.ErrNotFound) {
				return "", err
			} else {
				state.Resources[id] = "missing"
			}
		}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func mergeCloudRetired(old, next *CloudCollections) *CloudCollections {
	if old == nil {
		return next
	}
	if next == nil {
		copy := *old
		copy.Collections = append([]CloudCollection(nil), old.Collections...)
		next = &copy
	}
	seen := map[string]bool{}
	for _, c := range next.Collections {
		seen[c.CollectionID] = true
	}
	for _, c := range old.Collections {
		if seen[c.CollectionID] {
			continue
		}
		c.Retired = true
		c.Records, c.File = nil, ""
		c.RecordCount, c.ExportedCount = 0, 0
		c.Truncated, c.TruncatedReason = false, ""
		c.SnapshotSHA256 = ""
		next.Collections = append(next.Collections, c)
	}
	return next
}

// cloudCollectionLineage reports deterministic Collection IDs that already
// existed in UNS before the current import. This durable row evidence covers
// both owned and shared Collections and survives a failed common-DB manifest
// commit, so a retry cannot mistake a previously revoked grant for a new grant.
// Snapshot it before creating Collections so rows created by this transaction
// are not mistaken for existing grants.
func cloudCollectionLineage(ctx context.Context, appID string, manifest *CloudCollections) (map[string]bool, error) {
	result := map[string]bool{}
	if manifest == nil {
		return result, nil
	}
	ids := make([]string, 0, len(manifest.Collections))
	for _, c := range manifest.Collections {
		if c.Retired {
			continue
		}
		if id := cloudResourceID(appID, "collection", c.CollectionID); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return result, nil
	}
	var rows []repo.UnsMeta
	err := repo.GetUnsConn(ctx).WithContext(ctx).
		Select("id").
		Where("kind='collection' AND mount_id IS NULL AND id IN ?", ids).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.ID] = true
	}
	return result, nil
}

func validateCloudGrantEvolution(installed *Bundle, appID string, next *CloudCollections) error {
	if installed == nil || installed.CloudCollections == nil || next == nil {
		return nil
	}
	previous := map[string]CloudCollection{}
	for _, c := range installed.CloudCollections.Collections {
		previous[c.CollectionID] = c
	}
	for _, c := range next.Collections {
		if c.Retired {
			continue
		}
		old, ok := previous[c.CollectionID]
		if !ok {
			if !c.OwnedBySourceApp {
				return cloudPlanConflict(c.Alias, "a new shared Collection requires explicit administrator grant review")
			}
			continue
		}
		if !strings.EqualFold(old.Alias, c.Alias) || old.OwnedBySourceApp != c.OwnedBySourceApp || old.OwnerAppID != c.OwnerAppID {
			return cloudPlanConflict(c.Alias, "stable identity, alias or ownership changed")
		}
		if !sameCloudPermissions(old.grantPermissions(), c.grantPermissions()) {
			return cloudPlanConflict(c.Alias, "package permission changes require an explicit administrator grant review")
		}
	}
	return nil
}

func sameCloudPermissions(a, b []string) bool {
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	slices.Sort(x)
	slices.Sort(y)
	return strings.Join(x, "\x00") == strings.Join(y, "\x00")
}
