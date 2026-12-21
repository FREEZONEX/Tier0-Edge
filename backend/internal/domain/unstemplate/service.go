package unstemplate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"backend/internal/domain/asset"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
)

type Service struct {
	uns                  *unsv2.Service
	assets               *asset.Service
	initialStorageTarget func(centerID, collectionID string) (string, error)
}

func New(uns *unsv2.Service, assets *asset.Service, initialStorageTarget func(string, string) (string, error)) *Service {
	return &Service{uns: uns, assets: assets, initialStorageTarget: initialStorageTarget}
}

type node struct {
	row    repo.UnsMeta
	doc    unsmeta.Document
	kind   string
	name   string
	parent string
}

func (n node) id() string { return n.row.ID }

func (s *Service) Summary(ctx context.Context) (Summary, error) {
	nodes, err := s.loadNodes(ctx)
	if err != nil {
		return Summary{}, err
	}
	out := Summary{}
	for _, item := range nodes {
		switch item.kind {
		case "directory":
			out.Directories++
		case "topic":
			out.Topics++
		case "collection":
			out.Collections++
			_, total, err := repo.NewUnsMetaRepo(ctx).Records(ctx, item.id(), "", 1, 1)
			if err != nil {
				return Summary{}, err
			}
			out.Records += int(total)
		}
	}
	return out, nil
}

func (s *Service) loadNodes(ctx context.Context) ([]node, error) {
	const size = 500
	out := []node{}
	for page := 1; ; page++ {
		rows, total, err := repo.NewUnsMetaRepo(ctx).List(ctx, "", false, page, size)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.MountID != nil {
				continue
			}
			kind := row.Kind
			if kind == "folder" {
				kind = "directory"
			}
			if kind != "directory" && kind != "topic" && kind != "collection" {
				continue
			}
			var doc unsmeta.Document
			if err := json.Unmarshal(row.Data, &doc); err != nil {
				return nil, fmt.Errorf("decode %s %s: %w", kind, row.ID, err)
			}
			out = append(out, node{row: row, doc: doc, kind: kind, name: doc.Name, parent: doc.ParentID})
		}
		if len(rows) < size || int64(page*size) >= total {
			break
		}
	}
	return out, nil
}

func indexNodes(nodes []node) (map[string]node, map[string][]string) {
	byID := make(map[string]node, len(nodes))
	children := make(map[string][]string, len(nodes))
	for _, item := range nodes {
		byID[item.id()] = item
		children[item.parent] = append(children[item.parent], item.id())
	}
	return byID, children
}

func (s *Service) selection(ctx context.Context, nodes []node, opts ExportOptions) (map[string]bool, error) {
	byID, children := indexNodes(nodes)
	if opts.All || (len(opts.NodeIDs) == 0 && len(opts.CollectionIDs) == 0) {
		out := make(map[string]bool, len(nodes))
		for _, item := range nodes {
			out[item.id()] = true
		}
		return out, nil
	}
	selected := map[string]bool{}
	var add func(string)
	add = func(id string) {
		if id == "" || selected[id] {
			return
		}
		if _, ok := byID[id]; !ok {
			return
		}
		selected[id] = true
		for _, child := range children[id] {
			add(child)
		}
	}
	for _, id := range opts.NodeIDs {
		add(strings.TrimSpace(id))
	}
	for _, id := range opts.CollectionIDs {
		add(strings.TrimSpace(id))
	}
	// A Topic references Collections, which are leaves in the metadata tree.
	for id := range selected {
		if item := byID[id]; item.kind == "topic" {
			for _, ref := range topicCollectionIDs(item.doc) {
				if target, ok := byID[ref]; ok && target.kind == "collection" {
					selected[ref] = true
				}
			}
		}
	}
	// Ancestors carry path information only. Expanding them would include siblings.
	for id := range selected {
		for parent := byID[id].parent; parent != "" && !selected[parent]; parent = byID[parent].parent {
			if _, ok := byID[parent]; !ok {
				break
			}
			selected[parent] = true
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("no matching UNS template nodes")
	}
	return selected, nil
}

func topicCollectionIDs(doc unsmeta.Document) []string {
	out := []string{}
	if doc.CollectionID != "" {
		out = append(out, doc.CollectionID)
	}
	for _, field := range doc.Fields {
		if field.CollectionID != "" {
			out = append(out, field.CollectionID)
		}
	}
	return out
}

func directoryPath(id string, byID map[string]node) []string {
	parts := []string{}
	seen := map[string]bool{}
	for id != "" && !seen[id] {
		seen[id] = true
		item, ok := byID[id]
		if !ok {
			break
		}
		if item.kind == "collection" || item.kind == "topic" {
			id = item.parent
			continue
		}
		parts = append([]string{item.name}, parts...)
		id = item.parent
	}
	if len(parts) > maxDirectoryDepth {
		parts = parts[len(parts)-maxDirectoryDepth:]
	}
	return parts
}

func marshalDoc(doc unsmeta.Document) (json.RawMessage, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func unmarshalDoc(raw json.RawMessage) (unsmeta.Document, error) {
	var doc unsmeta.Document
	if len(raw) == 0 {
		return doc, errors.New("missing document")
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return doc, err
	}
	return doc, nil
}

func (s *Service) collectionRecordCount(ctx context.Context, id string) (int, error) {
	_, total, err := repo.NewUnsMetaRepo(ctx).Records(ctx, id, "", 1, 1)
	return int(total), err
}

func (s *Service) Exportable(ctx context.Context) (Exportable, error) {
	nodes, err := s.loadNodes(ctx)
	if err != nil {
		return Exportable{}, err
	}
	byID, _ := indexNodes(nodes)
	out := Exportable{Summary: Summary{}, Nodes: []NodeInfo{}, Collections: []CollectionInfo{}}
	paths := map[string][]string{}
	var pathOf func(string) []string
	pathOf = func(id string) []string {
		if parts, ok := paths[id]; ok {
			return parts
		}
		item, ok := byID[id]
		if !ok {
			return nil
		}
		parts := pathOf(item.parent)
		parts = append(parts, item.name)
		paths[id] = parts
		return parts
	}
	for _, item := range nodes {
		switch item.kind {
		case "directory":
			out.Summary.Directories++
		case "topic":
			out.Summary.Topics++
		case "collection":
			out.Summary.Collections++
		}
		if item.kind == "collection" {
			_, total, err := repo.NewUnsMetaRepo(ctx).Records(ctx, item.id(), "", 1, 1)
			if err != nil {
				return Exportable{}, err
			}
			out.Collections = append(out.Collections, CollectionInfo{ID: item.id(), Name: item.name, ParentID: item.parent, Path: strings.Join(directoryPath(item.parent, byID), "/"), Records: int(total)})
			out.Summary.Records += int(total)
			continue
		}
		out.Nodes = append(out.Nodes, NodeInfo{ID: item.id(), Kind: item.kind, Name: item.name, ParentID: item.parent, Path: strings.Join(pathOf(item.id()), "/")})
	}
	return out, nil
}
