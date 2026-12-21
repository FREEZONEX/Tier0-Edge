package sourcestream

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Bound metadata observations across the private protocol runtime boundary.
const StructureScanTimeout = 5 * time.Minute
const MaxStructureSnapshotBytes = 32 << 20

// StructureScanner returns a complete snapshot of a binding's declared tags.
// A failed or incomplete scan must return an error. Values never participate.
type StructureScanner interface {
	ScanStructure(context.Context, int64, RuntimeSource, Credential) ([]StructureTag, error)
}

type StructureTag struct {
	Key       string      `json:"key"`
	Name      string      `json:"name"`
	Type      string      `json:"type"`
	Signature string      `json:"signature"`
	Path      [][2]string `json:"path,omitempty"`
	Matches   bool        `json:"matches"`
}

type mappedTag struct {
	Name      string
	Type      string
	Signature string
	Target    string
	Missing   bool `json:",omitempty"`
}

type structureChange struct{ target, kind, name, before, after string }

func (c structureChange) description(labels map[string]string) string {
	return strings.NewReplacer("{name}", c.name, "{before}", c.before, "{after}", c.after).Replace(labels[c.kind])
}

// A prior target is retained when a rename or new type stops matching a rule.
func compareStructure(previous, observed map[string]mappedTag) []structureChange {
	seen := make(map[string]bool, len(observed))
	var changes []structureChange
	for key, tag := range observed {
		seen[key] = true
		before, exists := previous[key]
		target := tag.Target
		if target == "" {
			target = before.Target
		}
		if target == "" {
			delete(observed, key)
			continue
		}
		add := func(change structureChange) {
			change.target = target
			changes = append(changes, change)
			if before.Target != "" && before.Target != target {
				change.target = before.Target
				changes = append(changes, change)
			}
		}
		if !exists {
			add(structureChange{kind: "added", name: tag.Name})
		} else {
			if before.Name != tag.Name {
				add(structureChange{kind: "renamed", before: before.Name, after: tag.Name})
			}
			if before.Signature != tag.Signature {
				kind := "typeChanged"
				if before.Type == tag.Type {
					kind = "declarationChanged"
				}
				add(structureChange{kind: kind, name: tag.Name, before: before.Type, after: tag.Type})
			}
		}
		if tag.Target == "" {
			delete(observed, key)
		}
	}
	for key, before := range previous {
		if seen[key] {
			continue
		}
		if before.Missing {
			changes = append(changes, structureChange{target: before.Target, kind: "deleted", name: before.Name})
			continue
		}
		before.Missing = true
		observed[key] = before
	}
	slices.SortFunc(changes, func(a, b structureChange) int {
		return cmp.Or(
			strings.Compare(a.target, b.target),
			strings.Compare(a.kind, b.kind),
			strings.Compare(a.name, b.name),
			strings.Compare(a.before, b.before),
			strings.Compare(a.after, b.after),
		)
	})
	return changes
}

// The guided editor freezes these indexes from the same routes that generate
// its executable writes. Only actual write dependencies of the release qualify.
type structureMapping struct {
	UserIDs, GroupIDs    []string
	SourceID, EntryID    string
	Target               string
	Outputs              []string
	Routes, FolderRoutes map[string]int
	Depth                int
	Ancestors            [][2]string
	OmitRoot             [2]string
}

func (m structureMapping) target(tag StructureTag) string {
	if m.Target != "" {
		return m.Target
	}
	index, ok := m.Routes[tag.Key]
	if !ok && len(tag.Path) > 0 && m.Depth > 0 {
		path := append(slices.Clone(m.Ancestors), tag.Path...)
		if len(path) > 1 && path[0] == m.OmitRoot {
			path = path[1:]
		}
		var key bytes.Buffer
		encoder := json.NewEncoder(&key)
		encoder.SetEscapeHTML(false)
		_ = encoder.Encode(path[:min(m.Depth, len(path))])
		index, ok = m.FolderRoutes[strings.TrimSpace(key.String())]
	}
	if !ok || index < 0 || index >= len(m.Outputs) {
		return ""
	}
	return m.Outputs[index]
}
