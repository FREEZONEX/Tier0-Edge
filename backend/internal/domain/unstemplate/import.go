package unstemplate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"

	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrConflict = errors.New("uns template conflict")

type plannedNode struct {
	TemplateID string
	Kind       string
	LocalID    string
	Parent     string
	Name       string
	Path       []string
	Doc        unsmeta.Document
	Raw        json.RawMessage
	Action     string
}

type plannedCollection struct {
	Entry   CollectionEntry
	LocalID string
	Parent  string
	Doc     unsmeta.Document
	Raw     json.RawMessage
	Action  string
}

type plan struct {
	root        *plannedNode
	nodes       []plannedNode
	collections []plannedCollection
	conflicts   []string
	summary     Summary
}

func (s *Service) Preview(ctx context.Context, fileID, targetRootID string) (*Preview, error) {
	zipPath, cleanup, err := s.openZip(ctx, fileID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	parsed, err := parseTemplate(ctx, zipPath)
	if err != nil {
		return nil, err
	}
	defer parsed.close()
	pl, err := s.buildPlan(ctx, parsed, ImportOptions{TargetRootID: targetRootID, NodeIDs: nil, CollectionIDs: nil})
	if err != nil {
		return nil, err
	}
	out := &Preview{Meta: parsed.meta, Summary: pl.summary, Conflicts: pl.conflicts}
	if pl.root != nil {
		out.Nodes = append(out.Nodes, NodePlan{ID: pl.root.TemplateID, Kind: "directory", Name: pl.root.Name, Path: "/", Action: pl.root.Action})
	}
	for _, node := range pl.nodes {
		out.Nodes = append(out.Nodes, NodePlan{ID: node.TemplateID, Kind: node.Kind, Name: node.Name, Path: "/" + strings.Join(node.Path, "/"), Action: node.Action})
	}
	for _, item := range pl.collections {
		out.Collections = append(out.Collections, CollectionPlan{
			CollectionID: item.Entry.CollectionID,
			Name:         item.Entry.Name,
			Path:         "/" + strings.Join(item.Entry.DirectoryPath, "/"),
			Action:       item.Action,
			Records:      item.Entry.ExportedCount,
			Truncated:    item.Entry.Truncated,
		})
	}
	return out, nil
}

func (s *Service) Import(ctx context.Context, opts ImportOptions, fileID string) (*ImportResult, error) {
	zipPath, cleanup, err := s.openZip(ctx, fileID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	parsed, err := parseTemplate(ctx, zipPath)
	if err != nil {
		return nil, err
	}
	defer parsed.close()
	var result *ImportResult
	err = repo.MetadataEventTransaction(ctx, repo.GetUnsConn(ctx), func(tx *gorm.DB) error {
		var applyErr error
		result, applyErr = s.importTemplate(repo.WithUnsTransaction(ctx, tx), parsed, opts)
		return applyErr
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Service) importTemplate(ctx context.Context, parsed *parsedTemplate, opts ImportOptions) (*ImportResult, error) {
	pl, err := s.buildPlan(ctx, parsed, opts)
	if err != nil {
		return nil, err
	}
	if len(pl.conflicts) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrConflict, strings.Join(pl.conflicts, "; "))
	}
	baseKey := strings.TrimSpace(opts.IdempotencyKey)
	if baseKey == "" {
		baseKey = uuid.NewString()
	}
	result := &ImportResult{}
	if pl.root != nil && pl.root.Action == "create" {
		if err := s.applyNodes(ctx, []plannedNode{*pl.root}, baseKey+":root"); err != nil {
			return nil, err
		}
		result.Directories = 1
	} else if pl.root != nil {
		result.Reused++
	}
	dirs := []plannedNode{}
	topics := []plannedNode{}
	for _, node := range pl.nodes {
		if node.Kind == "directory" {
			dirs = append(dirs, node)
		} else {
			topics = append(topics, node)
		}
	}
	if err := s.applyNodes(ctx, dirs, baseKey+":dirs"); err != nil {
		return nil, err
	}
	for _, node := range dirs {
		if node.Action == "create" {
			result.Directories++
		} else {
			result.Reused++
		}
	}
	if err := s.applyCollections(ctx, pl.collections, baseKey+":collections"); err != nil {
		return nil, err
	}
	for _, item := range pl.collections {
		if item.Action == "create" {
			result.Collections++
		} else {
			result.Reused++
		}
	}
	if err := s.applyNodes(ctx, topics, baseKey+":topics"); err != nil {
		return nil, err
	}
	for _, node := range topics {
		if node.Action == "create" {
			result.Topics++
		} else {
			result.Reused++
		}
	}
	for _, item := range pl.collections {
		if item.Action != "create" || item.Entry.ExportedCount == 0 || item.Entry.File == "" {
			continue
		}
		recordsCtx, err := unsmeta.WithInitialCollectionStorage(ctx, item.LocalID, s.initialStorageTarget)
		if err != nil {
			return nil, err
		}
		n, err := s.applyRecords(recordsCtx, parsed, item, baseKey+":records:"+item.Entry.CollectionID)
		if err != nil {
			return nil, err
		}
		result.Records += n
	}
	return result, nil
}

func (s *Service) buildPlan(ctx context.Context, p *parsedTemplate, opts ImportOptions) (*plan, error) {
	selectedTree, selectedCollections, err := selectTemplate(p, opts)
	if err != nil {
		return nil, err
	}
	pl := &plan{}
	rootID, rootDoc, rootAction, err := s.resolveRoot(ctx, p, opts.TargetRootID)
	if err != nil {
		return nil, err
	}
	pl.root = &plannedNode{Kind: "directory", LocalID: rootID, Name: rootDoc.Name, Action: rootAction}
	rootDocRaw, _ := marshalDoc(rootDoc)
	pl.root.Doc = rootDoc
	pl.root.Raw = rootDocRaw
	if rootAction == "conflict" {
		pl.conflicts = append(pl.conflicts, "directory "+rootDoc.Name)
	}

	byID := map[string]TreeNode{}
	for _, node := range p.tree.Nodes {
		byID[node.ID] = node
	}
	// Path and local ID for each selected tree node.
	paths := map[string][]string{}
	var pathOf func(string) []string
	pathOf = func(id string) []string {
		if out, ok := paths[id]; ok {
			return out
		}
		node, ok := byID[id]
		if !ok {
			return nil
		}
		var out []string
		if node.ParentID != "" {
			out = append(out, pathOf(node.ParentID)...)
		}
		out = append(out, docName(node))
		paths[id] = out
		return out
	}
	collections := map[string]string{}
	for _, entry := range p.manifest.Collections {
		collections[entry.CollectionID] = localCollectionID(rootID, p.meta.TemplateID, entry.CollectionID)
	}
	for _, node := range p.tree.Nodes {
		if !selectedTree[node.ID] {
			continue
		}
		parentPath := pathOf(node.ParentID)
		if node.ParentID == "" {
			parentPath = nil
		}
		doc, err := unmarshalDoc(node.Document)
		if err != nil {
			return nil, err
		}
		localID := localNodeID(rootID, p.meta.TemplateID, node.ID)
		if node.Kind == "directory" {
			localID = localDirID(rootID, p.meta.TemplateID, pathOf(node.ID))
		}
		parentLocal := rootID
		if node.ParentID != "" {
			parentLocal = localNodeForPath(rootID, p.meta.TemplateID, parentPath, byID[node.ParentID].Kind, node.ParentID)
			if byID[node.ParentID].Kind == "directory" {
				parentLocal = localDirID(rootID, p.meta.TemplateID, pathOf(node.ParentID))
			}
		}
		doc.ParentID = parentLocal
		doc.NodeType = ""
		if node.Kind == "directory" {
			doc.ViewMode = ""
			doc.CollectionID = ""
			doc.Fields = nil
			doc.RecordSchema = nil
			doc.SampleSchema = nil
			doc.SampleSchemaMode = ""
			doc.Indexes = nil
			doc.Semantics = nil
		}
		if node.Kind == "topic" {
			doc.RecordSchema = nil
			doc.SampleSchema = nil
			doc.SampleSchemaMode = ""
			doc.Indexes = nil
			doc.Semantics = nil
			if doc.CollectionID != "" {
				mapped, ok := collections[doc.CollectionID]
				if !ok {
					return nil, fmt.Errorf("topic %s references missing Collection %s", node.ID, doc.CollectionID)
				}
				doc.CollectionID = mapped
			}
			for i := range doc.Fields {
				if doc.Fields[i].CollectionID != "" {
					mapped, ok := collections[doc.Fields[i].CollectionID]
					if !ok {
						return nil, fmt.Errorf("topic %s references missing Collection %s", node.ID, doc.Fields[i].CollectionID)
					}
					doc.Fields[i].CollectionID = mapped
				}
			}
		}
		raw, err := marshalDoc(doc)
		if err != nil {
			return nil, err
		}
		action, err := s.actionFor(ctx, node.Kind, localID, parentLocal, doc, raw)
		if err != nil {
			return nil, err
		}
		if action == "conflict" {
			pl.conflicts = append(pl.conflicts, node.Kind+" "+node.ID)
		}
		pl.nodes = append(pl.nodes, plannedNode{
			TemplateID: node.ID,
			Kind:       node.Kind,
			LocalID:    localID,
			Parent:     parentLocal,
			Name:       doc.Name,
			Path:       pathOf(node.ID),
			Doc:        doc,
			Raw:        raw,
			Action:     action,
		})
		if node.Kind == "directory" {
			pl.summary.Directories++
		} else {
			pl.summary.Topics++
		}
	}
	// Collection directories may not be present in uns.json; synthesize them.
	dirs := map[string]plannedNode{}
	for _, existing := range pl.nodes {
		if existing.Kind == "directory" {
			dirs[existing.LocalID] = existing
		}
	}
	for _, entry := range p.manifest.Collections {
		if !selectedCollections[entry.CollectionID] {
			continue
		}
		parent := rootID
		for i := range entry.DirectoryPath {
			path := entry.DirectoryPath[:i+1]
			id := localDirID(rootID, p.meta.TemplateID, path)
			if _, exists := dirs[id]; exists {
				parent = id
				continue
			}
			doc := unsmeta.Document{SchemaVersion: 1, Name: path[i], ParentID: parent}
			raw, _ := marshalDoc(doc)
			action, err := s.actionFor(ctx, "directory", id, parent, doc, raw)
			if err != nil {
				return nil, err
			}
			if action == "conflict" {
				pl.conflicts = append(pl.conflicts, "directory "+strings.Join(path, "/"))
			}
			item := plannedNode{Kind: "directory", LocalID: id, Parent: parent, Name: path[i], Path: path, Doc: doc, Raw: raw, Action: action}
			dirs[id] = item
			pl.nodes = append(pl.nodes, item)
			pl.summary.Directories++
			parent = id
		}
	}
	for _, entry := range p.manifest.Collections {
		if !selectedCollections[entry.CollectionID] {
			continue
		}
		parent := rootID
		if len(entry.DirectoryPath) > 0 {
			parent = localDirID(rootID, p.meta.TemplateID, entry.DirectoryPath)
		}
		doc, err := collectionDocument(entry, parent)
		if err != nil {
			return nil, err
		}
		raw, err := marshalDoc(doc)
		if err != nil {
			return nil, err
		}
		localID := collections[entry.CollectionID]
		action, err := s.actionFor(ctx, "collection", localID, parent, doc, raw)
		if err != nil {
			return nil, err
		}
		if action == "conflict" {
			pl.conflicts = append(pl.conflicts, "collection "+entry.CollectionID)
		}
		pl.collections = append(pl.collections, plannedCollection{Entry: entry, LocalID: localID, Parent: parent, Doc: doc, Raw: raw, Action: action})
		pl.summary.Collections++
		pl.summary.Records += entry.ExportedCount
		if entry.Truncated {
			pl.summary.Truncated++
		}
	}
	sort.SliceStable(pl.nodes, func(i, j int) bool {
		if pl.nodes[i].Kind != pl.nodes[j].Kind {
			return pl.nodes[i].Kind == "directory"
		}
		return len(pl.nodes[i].Path) < len(pl.nodes[j].Path)
	})
	return pl, nil
}

func (s *Service) resolveRoot(ctx context.Context, p *parsedTemplate, targetRootID string) (string, unsmeta.Document, string, error) {
	if targetRootID != "" {
		row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, targetRootID, true, "directory")
		if err != nil {
			return "", unsmeta.Document{}, "", fmt.Errorf("target root directory not found")
		}
		if row.DeletedAt != 0 || row.MountID != nil {
			return "", unsmeta.Document{}, "", fmt.Errorf("target root directory is unavailable")
		}
		var doc unsmeta.Document
		if err := json.Unmarshal(row.Data, &doc); err != nil {
			return "", unsmeta.Document{}, "", err
		}
		return targetRootID, doc, "reuse", nil
	}
	rootID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("unstemplate-root/"+p.meta.TemplateID)).String()
	doc := unsmeta.Document{SchemaVersion: 1, Name: p.meta.Name}
	raw, _ := marshalDoc(doc)
	action, err := s.actionFor(ctx, "directory", rootID, "", doc, raw)
	if err != nil {
		return "", unsmeta.Document{}, "", err
	}
	return rootID, doc, action, nil
}

func (s *Service) actionFor(ctx context.Context, kind, id, parent string, doc unsmeta.Document, raw json.RawMessage) (string, error) {
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, kind)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return "", err
	}
	if errors.Is(err, repo.ErrNotFound) {
		exists, err := repo.NewUnsMetaRepo(ctx).NamespaceNameExists(ctx, parent, doc.Name)
		if err != nil {
			return "", err
		}
		if exists {
			return "conflict", nil
		}
		return "create", nil
	}
	if row.DeletedAt != 0 || row.MountID != nil {
		return "conflict", nil
	}
	var current unsmeta.Document
	if err := json.Unmarshal(row.Data, &current); err != nil {
		return "conflict", nil
	}
	currentRaw, _ := marshalDoc(current)
	if string(currentRaw) != string(raw) {
		return "conflict", nil
	}
	return "reuse", nil
}

func (s *Service) applyNodes(ctx context.Context, nodes []plannedNode, key string) error {
	changes := []unsv2.Change{}
	for i, node := range nodes {
		if node.Action != "create" {
			continue
		}
		changes = append(changes, unsv2.Change{
			OpID:   fmt.Sprintf("meta-%d", i),
			Action: "meta.create",
			Kind:   node.Kind,
			ID:     unsv2.Identity{ID: node.LocalID},
			Data:   node.Raw,
		})
	}
	return s.applyChanges(ctx, changes, key)
}

func (s *Service) applyCollections(ctx context.Context, items []plannedCollection, key string) error {
	changes := []unsv2.Change{}
	for i, item := range items {
		if item.Action != "create" {
			continue
		}
		changes = append(changes, unsv2.Change{
			OpID:   fmt.Sprintf("collection-%d", i),
			Action: "meta.create",
			Kind:   "collection",
			ID:     unsv2.Identity{ID: item.LocalID},
			Data:   item.Raw,
		})
	}
	return s.applyChanges(ctx, changes, key)
}

func (s *Service) applyChanges(ctx context.Context, changes []unsv2.Change, key string) error {
	const batch = 200
	for start := 0; start < len(changes); start += batch {
		end := start + batch
		if end > len(changes) {
			end = len(changes)
		}
		if _, err := s.uns.Apply(ctx, unsv2.Batch{Mode: "sync", IdempotencyKey: key + ":" + strconv.Itoa(start/batch), Items: changes[start:end]}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) applyRecords(ctx context.Context, p *parsedTemplate, item plannedCollection, key string) (int, error) {
	f, ok := p.files[CollectionsDir+item.Entry.File]
	if !ok {
		return 0, fmt.Errorf("Collection %s record file is missing", item.Entry.CollectionID)
	}
	rc, err := f.Open()
	if err != nil {
		return 0, err
	}
	defer rc.Close()
	limited := &io.LimitedReader{R: rc, N: maxRecordBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 4096), maxLineBytes)
	const batchSize = 100
	changes := []unsv2.Change{}
	total, batchIndex := 0, 0
	flush := func() error {
		if len(changes) == 0 {
			return nil
		}
		if _, err := s.uns.Apply(ctx, unsv2.Batch{Mode: "sync", IdempotencyKey: key + ":" + strconv.Itoa(batchIndex), Items: changes}); err != nil {
			return err
		}
		changes = changes[:0]
		batchIndex++
		return nil
	}
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if limited.N <= 0 {
			return 0, fmt.Errorf("Collection %s record file exceeds %d bytes", item.Entry.CollectionID, maxRecordBytes)
		}
		if total >= item.Entry.ExportedCount {
			return 0, fmt.Errorf("Collection %s record count does not match the manifest", item.Entry.CollectionID)
		}
		var record Record
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return 0, err
		}
		changes = append(changes, unsv2.Change{
			OpID:         fmt.Sprintf("record-%d", total),
			Action:       "record.create",
			CollectionID: unsv2.Identity{ID: item.LocalID},
			ID:           unsv2.Identity{ID: record.ID},
			Data:         record.Data,
		})
		total++
		if len(changes) >= batchSize {
			if err := flush(); err != nil {
				return 0, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if limited.N <= 0 {
		return 0, fmt.Errorf("Collection %s record file exceeds %d bytes", item.Entry.CollectionID, maxRecordBytes)
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if err := flush(); err != nil {
		return 0, err
	}
	return total, nil
}

func selectTemplate(p *parsedTemplate, opts ImportOptions) (map[string]bool, map[string]bool, error) {
	tree := map[string]bool{}
	collections := map[string]bool{}
	if len(opts.NodeIDs) == 0 && len(opts.CollectionIDs) == 0 {
		for _, node := range p.tree.Nodes {
			tree[node.ID] = true
		}
		for _, entry := range p.manifest.Collections {
			collections[entry.CollectionID] = true
		}
		return tree, collections, nil
	}
	for _, id := range opts.NodeIDs {
		if strings.TrimSpace(id) == "" {
			for _, node := range p.tree.Nodes {
				tree[node.ID] = true
			}
			for _, entry := range p.manifest.Collections {
				collections[entry.CollectionID] = true
			}
			return tree, collections, nil
		}
	}
	byID := map[string]TreeNode{}
	children := map[string][]string{}
	for _, node := range p.tree.Nodes {
		byID[node.ID] = node
		children[node.ParentID] = append(children[node.ParentID], node.ID)
	}
	var addTree func(string)
	addTree = func(id string) {
		if tree[id] {
			return
		}
		if _, ok := byID[id]; !ok {
			return
		}
		tree[id] = true
		for _, child := range children[id] {
			addTree(child)
		}
	}
	for _, id := range opts.NodeIDs {
		addTree(strings.TrimSpace(id))
	}
	for _, id := range opts.CollectionIDs {
		collections[strings.TrimSpace(id)] = true
	}
	for changed := true; changed; {
		changed = false
		for id := range tree {
			node := byID[id]
			if node.Kind != "topic" {
				continue
			}
			doc, err := unmarshalDoc(node.Document)
			if err != nil {
				return nil, nil, err
			}
			for _, ref := range topicCollectionIDs(doc) {
				if !collections[ref] {
					collections[ref] = true
					changed = true
				}
			}
		}
	}
	for id := range tree {
		node := byID[id]
		for parent := node.ParentID; parent != ""; {
			if tree[parent] {
				break
			}
			tree[parent] = true
			parent = byID[parent].ParentID
		}
	}
	// A selected directory carries the Collections under it, matching the old UNS tree export.
	pathOf := func(id string) []string {
		parts := []string{}
		seen := map[string]bool{}
		for id != "" && !seen[id] {
			seen[id] = true
			node := byID[id]
			parts = append([]string{docName(node)}, parts...)
			id = node.ParentID
		}
		return parts
	}
	selectedDirs := [][]string{}
	for id := range tree {
		if byID[id].Kind == "directory" {
			selectedDirs = append(selectedDirs, pathOf(id))
		}
	}
	for _, entry := range p.manifest.Collections {
		if collections[entry.CollectionID] {
			continue
		}
		for _, dir := range selectedDirs {
			if len(dir) > len(entry.DirectoryPath) {
				continue
			}
			match := true
			for i := range dir {
				if dir[i] != entry.DirectoryPath[i] {
					match = false
					break
				}
			}
			if match {
				collections[entry.CollectionID] = true
				break
			}
		}
	}
	for id := range collections {
		found := false
		for _, entry := range p.manifest.Collections {
			if entry.CollectionID == id {
				found = true
				break
			}
		}
		if !found {
			return nil, nil, fmt.Errorf("Collection %s is not in the template", id)
		}
	}
	if len(tree) == 0 && len(collections) == 0 {
		return nil, nil, errors.New("no matching template nodes selected")
	}
	return tree, collections, nil
}

func docName(node TreeNode) string {
	var doc unsmeta.Document
	_ = json.Unmarshal(node.Document, &doc)
	return doc.Name
}

func localNodeID(root, template, id string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("unstemplate/"+root+"/"+template+"/node/"+id)).String()
}

func localDirID(root, template string, parts []string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("unstemplate/"+root+"/"+template+"/dir/"+strings.Join(parts, "/"))).String()
}

func localCollectionID(root, template, id string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("unstemplate/"+root+"/"+template+"/collection/"+id)).String()
}

func localNodeForPath(root, template string, parts []string, kind, id string) string {
	if kind == "directory" {
		return localDirID(root, template, parts)
	}
	return localNodeID(root, template, id)
}
