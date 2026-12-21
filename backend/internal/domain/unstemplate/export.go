package unstemplate

import (
	"archive/zip"
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"backend/internal/repo"

	"github.com/google/uuid"
)

func (s *Service) Export(ctx context.Context, opts ExportOptions) (*ExportFile, error) {
	nodes, err := s.loadNodes(ctx)
	if err != nil {
		return nil, err
	}
	byID, _ := indexNodes(nodes)
	selected, err := s.selection(ctx, nodes, opts)
	if err != nil {
		return nil, err
	}

	selectedIDs := make([]string, 0, len(selected))
	for id := range selected {
		selectedIDs = append(selectedIDs, id)
	}
	sort.Strings(selectedIDs)
	meta := Meta{
		FormatVersion: FormatVersion,
		TemplateID:    uuid.NewSHA1(uuid.NameSpaceOID, []byte("unstemplate/"+strings.Join(selectedIDs, ","))).String(),
		Name:          strings.TrimSpace(opts.Name),
		Version:       1,
		Changelog:     "",
		ExportedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	if meta.Name == "" {
		meta.Name = "UNS Template"
	}
	manifest := Manifest{
		FormatVersion: FormatVersion,
		ExportedAt:    meta.ExportedAt,
		Source:        ManifestSource{WorkspaceID: meta.Source.WorkspaceID, AppID: meta.TemplateID},
		Collections:   []CollectionEntry{},
	}
	tree := Tree{FormatVersion: FormatVersion, Nodes: []TreeNode{}}
	summary := Summary{}

	dir, err := os.MkdirTemp("", "uns-template-export-")
	if err != nil {
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()

	for _, item := range nodes {
		if !selected[item.id()] {
			continue
		}
		switch item.kind {
		case "directory", "topic":
			tree.Nodes = append(tree.Nodes, TreeNode{
				ID:       item.id(),
				Kind:     item.kind,
				ParentID: item.parent,
				Document: item.row.Data,
			})
			if item.kind == "directory" {
				summary.Directories++
			} else {
				summary.Topics++
			}
		case "collection":
			entry, records, truncated, err := s.exportCollection(ctx, item, byID, opts.IncludeRecords, dir, summary.Records)
			if err != nil {
				return nil, err
			}
			manifest.Collections = append(manifest.Collections, entry)
			summary.Collections++
			summary.Records += records
			if truncated {
				summary.Truncated++
			}
		}
	}

	zipPath := filepath.Join(os.TempDir(), "uns-template-"+uuid.NewString()+".zip")
	if err := writeTemplateZip(zipPath, meta, tree, manifest, dir); err != nil {
		return nil, err
	}
	_ = os.RemoveAll(dir)
	cleanup = false
	return &ExportFile{
		Path:    zipPath,
		Name:    sanitizeFilename(meta.Name) + ".uns-template.zip",
		Summary: summary,
	}, nil
}

func (s *Service) exportCollection(ctx context.Context, item node, byID map[string]node, includeRecords bool, dir string, totalAlready int) (CollectionEntry, int, bool, error) {
	entry := CollectionEntry{
		CollectionID:     item.id(),
		File:             "",
		OwnerAppID:       "",
		OwnedBySourceApp: false,
		Alias:            "",
		Name:             item.doc.Name,
		Description:      item.doc.Description,
		DirectoryPath:    directoryPath(item.parent, byID),
		Permissions:      []string{},
		RecordCount:      0,
		ExportedCount:    0,
	}
	if item.doc.RecordSchema != nil {
		raw, err := json.Marshal(item.doc.RecordSchema)
		if err != nil {
			return entry, 0, false, err
		}
		entry.RecordSchema = raw
	}
	if item.doc.SampleSchema != nil {
		raw, err := json.Marshal(item.doc.SampleSchema)
		if err != nil {
			return entry, 0, false, err
		}
		entry.SampleSchema = raw
	}
	indexes, err := json.Marshal(item.doc.Indexes)
	if err != nil {
		return entry, 0, false, err
	}
	if len(item.doc.Indexes) == 0 {
		indexes = []byte("[]")
	}
	entry.Indexes = indexes
	if item.doc.SampleSchemaMode != "" {
		entry.SampleSchemaMode = item.doc.SampleSchemaMode
	}
	if item.doc.Semantics != nil {
		if raw, err := json.Marshal(item.doc.Semantics); err == nil {
			entry.Semantics = raw
		}
	}

	_, total, err := repo.NewUnsMetaRepo(ctx).Records(ctx, item.id(), "", 1, 1)
	if err != nil {
		return entry, 0, false, err
	}
	entry.RecordCount = int(total)

	if !includeRecords || total == 0 {
		return entry, 0, false, nil
	}

	file := item.id() + ".ndjson"
	path := filepath.Join(dir, file)
	f, err := os.Create(path)
	if err != nil {
		return entry, 0, false, err
	}
	w := bufio.NewWriter(f)
	written, _, reason, err := s.writeRecords(ctx, item.id(), w, maxRecords-totalAlready)
	closeErr := f.Close()
	if err != nil {
		return entry, 0, false, err
	}
	if closeErr != nil {
		return entry, 0, false, closeErr
	}
	if written == 0 {
		_ = os.Remove(path)
		return entry, 0, reason == "max_records", nil
	}
	entry.File = file
	entry.ExportedCount = written
	entry.Truncated = reason != ""
	entry.TruncatedReason = reason
	return entry, written, reason != "", nil
}

func (s *Service) writeRecords(ctx context.Context, collectionID string, w *bufio.Writer, budget int) (int, int, string, error) {
	if budget <= 0 {
		return 0, 0, "max_records", nil
	}
	written, bytes := 0, 0
	for page := 1; ; page++ {
		rows, total, err := repo.NewUnsMetaRepo(ctx).Records(ctx, collectionID, "", page, 500)
		if err != nil {
			return written, bytes, "", err
		}
		for _, row := range rows {
			if written >= budget || written >= maxRecords {
				return written, bytes, "max_records", w.Flush()
			}
			line, err := json.Marshal(Record{ID: row.ID, Data: row.Data})
			if err != nil {
				return written, bytes, "", err
			}
			if len(line) > maxLineBytes {
				return written, bytes, "max_bytes", w.Flush()
			}
			if bytes+len(line)+1 > maxRecordBytes {
				return written, bytes, "max_bytes", w.Flush()
			}
			if _, err := w.Write(append(line, '\n')); err != nil {
				return written, bytes, "", err
			}
			written++
			bytes += len(line) + 1
		}
		if len(rows) < 500 || int64(page*500) >= total {
			break
		}
	}
	return written, bytes, "", w.Flush()
}

func writeTemplateZip(path string, meta Meta, tree Tree, manifest Manifest, srcDir string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	writeJSON := func(name string, value any) error {
		raw, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(append(raw, '\n'))
		return err
	}
	if err := writeJSON(MetaFile, meta); err != nil {
		_ = zw.Close()
		_ = f.Close()
		return err
	}
	if err := writeJSON(TreeFile, tree); err != nil {
		_ = zw.Close()
		_ = f.Close()
		return err
	}
	if err := writeJSON(ManifestFile, manifest); err != nil {
		_ = zw.Close()
		_ = f.Close()
		return err
	}
	for _, entry := range manifest.Collections {
		if entry.File == "" {
			continue
		}
		w, err := zw.Create(CollectionsDir + entry.File)
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			return err
		}
		raw, err := os.ReadFile(filepath.Join(srcDir, entry.File))
		if err != nil {
			_ = zw.Close()
			_ = f.Close()
			return err
		}
		if _, err := w.Write(raw); err != nil {
			_ = zw.Close()
			_ = f.Close()
			return err
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func sanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "\x00", "")
	name = replacer.Replace(name)
	if name == "" {
		return "uns-template"
	}
	return name
}
