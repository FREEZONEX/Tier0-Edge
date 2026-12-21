package unstemplate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strings"

	"backend/internal/domain/common"
	"backend/internal/domain/unsmeta"
)

func jsonUnmarshal(raw []byte, value any) error {
	return json.Unmarshal(raw, value)
}

func validateMeta(meta Meta) error {
	if meta.FormatVersion != FormatVersion {
		return fmt.Errorf("unsupported template formatVersion %d", meta.FormatVersion)
	}
	if !unsmeta.ValidID(meta.TemplateID) {
		return fmt.Errorf("meta.json templateId is required")
	}
	if strings.TrimSpace(meta.Name) != meta.Name || meta.Name == "" || common.ExceedNameLimit(meta.Name) || common.ExceedDescLimit(meta.Description) {
		return fmt.Errorf("meta.json name/description is invalid")
	}
	return nil
}

func validateTree(p *parsedTemplate) error {
	if p.tree.FormatVersion != FormatVersion {
		return fmt.Errorf("uns.json formatVersion must be %d", FormatVersion)
	}
	byID := map[string]TreeNode{}
	for _, node := range p.tree.Nodes {
		if !unsmeta.ValidID(node.ID) {
			return fmt.Errorf("uns.json node %q has an invalid id", node.ID)
		}
		if _, exists := byID[node.ID]; exists {
			return fmt.Errorf("uns.json contains duplicate node %s", node.ID)
		}
		if node.Kind != "directory" && node.Kind != "topic" {
			return fmt.Errorf("uns.json node %s has unsupported kind %q", node.ID, node.Kind)
		}
		byID[node.ID] = node
	}
	for _, node := range p.tree.Nodes {
		if node.ParentID != "" {
			if _, ok := byID[node.ParentID]; !ok {
				return fmt.Errorf("uns.json node %s references missing parent %s", node.ID, node.ParentID)
			}
		}
		seen := map[string]bool{}
		depth := 1
		for cursor := node; cursor.ParentID != ""; {
			if seen[cursor.ID] {
				return fmt.Errorf("uns.json contains a cycle at %s", node.ID)
			}
			seen[cursor.ID] = true
			parent, ok := byID[cursor.ParentID]
			if !ok {
				return fmt.Errorf("uns.json node %s references missing parent", node.ID)
			}
			cursor = parent
			depth++
		}
		if depth > maxDirectoryDepth {
			return fmt.Errorf("uns.json node %s exceeds %d directory levels", node.ID, maxDirectoryDepth)
		}
		doc, err := unmarshalDoc(node.Document)
		if err != nil {
			return fmt.Errorf("uns.json node %s: %w", node.ID, err)
		}
		if doc.SchemaVersion != 1 {
			return fmt.Errorf("uns.json node %s schemaVersion must be 1", node.ID)
		}
		kind := "folder"
		if node.Kind == "topic" {
			kind = "topic"
			if doc.ViewMode == "" {
				return fmt.Errorf("uns.json topic %s requires viewMode", node.ID)
			}
		}
		if err := doc.Validate(kind); err != nil {
			return fmt.Errorf("uns.json node %s: %w", node.ID, err)
		}
	}
	return nil
}

func validateManifest(ctx context.Context, p *parsedTemplate) error {
	if p.manifest.FormatVersion != FormatVersion {
		return fmt.Errorf("manifest formatVersion must be %d", FormatVersion)
	}
	if len(p.manifest.Collections) > maxCollections {
		return fmt.Errorf("manifest supports at most %d Collections", maxCollections)
	}
	ids, files := map[string]bool{}, map[string]bool{}
	total := 0
	for _, entry := range p.manifest.Collections {
		if !unsmeta.ValidID(entry.CollectionID) {
			return fmt.Errorf("manifest Collection %q has an invalid id", entry.CollectionID)
		}
		if ids[entry.CollectionID] {
			return fmt.Errorf("manifest contains duplicate Collection %s", entry.CollectionID)
		}
		ids[entry.CollectionID] = true
		if entry.File != "" {
			if path.Base(entry.File) != entry.File || strings.Contains(entry.File, "..") || path.Ext(entry.File) != ".ndjson" {
				return fmt.Errorf("Collection %s references an invalid NDJSON filename", entry.CollectionID)
			}
			if files[entry.File] {
				return fmt.Errorf("manifest reuses NDJSON filename %s", entry.File)
			}
			files[entry.File] = true
		}
		if entry.RecordCount < entry.ExportedCount || entry.ExportedCount < 0 || entry.ExportedCount > maxRecords {
			return fmt.Errorf("Collection %s has an invalid record count", entry.CollectionID)
		}
		// A template-only export omits the NDJSON file; RecordCount is then
		// informational and only ExportedCount must stay zero (checked below).
		if entry.File != "" && !entry.Truncated && entry.RecordCount != entry.ExportedCount {
			return fmt.Errorf("Collection %s record count does not match exportedCount", entry.CollectionID)
		}
		if entry.ExportedCount == 0 && entry.File != "" {
			return fmt.Errorf("Collection %s declares a file without records", entry.CollectionID)
		}
		if entry.File == "" && entry.ExportedCount != 0 {
			return fmt.Errorf("Collection %s has records but no file", entry.CollectionID)
		}
		total += entry.ExportedCount
		if total > maxRecords {
			return fmt.Errorf("template supports at most %d records", maxRecords)
		}
		if len(entry.DirectoryPath) > maxDirectoryDepth {
			return fmt.Errorf("Collection %s exceeds %d directory levels", entry.CollectionID, maxDirectoryDepth)
		}
		for _, name := range entry.DirectoryPath {
			if err := (unsmeta.Document{SchemaVersion: 1, Name: name}).Validate("folder"); err != nil {
				return fmt.Errorf("Collection %s directory %q is invalid", entry.CollectionID, name)
			}
		}
		doc, err := collectionDocument(entry, "")
		if err != nil {
			return fmt.Errorf("Collection %s: %w", entry.CollectionID, err)
		}
		if err := doc.Validate("collection"); err != nil {
			return fmt.Errorf("Collection %s: %w", entry.CollectionID, err)
		}
		if entry.File != "" {
			if err := scanRecordFile(ctx, p, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func collectionDocument(entry CollectionEntry, parent string) (unsmeta.Document, error) {
	var recordSchema *unsmeta.Schema
	if len(entry.RecordSchema) == 0 || bytes.Equal(bytes.TrimSpace(entry.RecordSchema), []byte("null")) {
		return unsmeta.Document{}, fmt.Errorf("recordSchema is required")
	}
	if err := json.Unmarshal(entry.RecordSchema, &recordSchema); err != nil || recordSchema == nil {
		return unsmeta.Document{}, fmt.Errorf("invalid recordSchema")
	}
	var sampleSchema *unsmeta.Schema
	if len(entry.SampleSchema) > 0 && !bytes.Equal(bytes.TrimSpace(entry.SampleSchema), []byte("null")) {
		if err := json.Unmarshal(entry.SampleSchema, &sampleSchema); err != nil {
			return unsmeta.Document{}, fmt.Errorf("invalid sampleSchema")
		}
	}
	indexes := []unsmeta.IndexSpec{}
	if len(entry.Indexes) > 0 && !bytes.Equal(bytes.TrimSpace(entry.Indexes), []byte("null")) {
		if err := json.Unmarshal(entry.Indexes, &indexes); err != nil {
			return unsmeta.Document{}, fmt.Errorf("invalid indexes")
		}
	}
	var semantics *unsmeta.CollectionSemantics
	if len(entry.Semantics) > 0 && !bytes.Equal(bytes.TrimSpace(entry.Semantics), []byte("null")) {
		if err := json.Unmarshal(entry.Semantics, &semantics); err != nil {
			return unsmeta.Document{}, fmt.Errorf("invalid semantics")
		}
	}
	return unsmeta.Document{
		SchemaVersion:    1,
		Name:             entry.Name,
		Description:      entry.Description,
		ParentID:         parent,
		RecordSchema:     recordSchema,
		SampleSchema:     sampleSchema,
		SampleSchemaMode: entry.SampleSchemaMode,
		Indexes:          indexes,
		Semantics:        semantics,
	}, nil
}

func scanRecordFile(ctx context.Context, p *parsedTemplate, entry CollectionEntry) error {
	f, ok := p.files[CollectionsDir+entry.File]
	if !ok {
		return fmt.Errorf("Collection %s record file is missing", entry.CollectionID)
	}
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	doc, err := collectionDocument(entry, "")
	if err != nil {
		return err
	}
	limited := &io.LimitedReader{R: rc, N: maxRecordBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), maxLineBytes)
	seen := map[string]bool{}
	count := 0
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if limited.N <= 0 {
			return fmt.Errorf("Collection %s record file exceeds %d bytes", entry.CollectionID, maxRecordBytes)
		}
		if count >= entry.ExportedCount {
			return fmt.Errorf("Collection %s record count does not match the manifest", entry.CollectionID)
		}
		if len(scanner.Bytes()) > maxLineBytes {
			return fmt.Errorf("Collection %s record exceeds %d bytes", entry.CollectionID, maxLineBytes)
		}
		var record Record
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("Collection %s: %w", entry.CollectionID, err)
		}
		if !unsmeta.ValidID(record.ID) || seen[record.ID] {
			return fmt.Errorf("Collection %s has an invalid or duplicate record ID", entry.CollectionID)
		}
		var data any
		decoder := json.NewDecoder(bytes.NewReader(record.Data))
		decoder.UseNumber()
		if decoder.Decode(&data) != nil || doc.RecordSchema == nil || !doc.RecordSchema.Accepts(data) {
			return fmt.Errorf("Collection %s record %s does not match its schema", entry.CollectionID, record.ID)
		}
		seen[record.ID] = true
		count++
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if limited.N <= 0 {
		return fmt.Errorf("Collection %s record file exceeds %d bytes", entry.CollectionID, maxRecordBytes)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if count != entry.ExportedCount {
		return fmt.Errorf("Collection %s record count does not match the manifest", entry.CollectionID)
	}
	return nil
}
