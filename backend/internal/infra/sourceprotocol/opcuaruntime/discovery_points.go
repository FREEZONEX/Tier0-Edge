package opcuaruntime

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"

	"github.com/google/uuid"
)

type discoveryRow struct {
	sourcestream.DiscoveryPoint
	search string
}

type discoverySnapshot struct {
	done <-chan struct{}
	rows func() []discoveryRow
}

func validDiscoveryID(id string) bool {
	return len(id) == 36 && uuid.Validate(id) == nil
}

// Each dynamic scan creates new descriptors. Reconciliation replaces the monitor's
// point pointer, never mutating a published descriptor. Only a reader builds the
// sorted index, once per scan; the watch never takes the reader's lock.
func (lease *watchLease) publishDiscovery(ctx context.Context, points []*discoveredPoint) {
	if lease == nil {
		return
	}
	lease.snapshot.Store(&discoverySnapshot{
		done: ctx.Done(),
		rows: sync.OnceValue(func() []discoveryRow { return indexDiscoveryPoints(points) }),
	})
}

func indexDiscoveryPoints(points []*discoveredPoint) []discoveryRow {
	rows := make([]discoveryRow, len(points))
	for i, point := range points {
		resource := point.resource
		metadata := resource.Metadata
		row := discoveryRow{DiscoveryPoint: sourcestream.DiscoveryPoint{
			NodeID:       metadataText(metadata, "nodeId"),
			NamespaceURI: metadataText(metadata, "namespaceUri"),
			Name:         resource.Name,
			DataType:     metadataText(metadata, "dataType"),
		}}
		if raw, ok := metadata["engineeringUnit"].(json.RawMessage); ok && len(raw) > 0 && raw[0] == '{' {
			var unit struct {
				Symbol string `json:"symbol"`
			}
			if json.Unmarshal(raw, &unit) == nil {
				row.Unit = unit.Symbol
			}
		}
		row.search = strings.ToLower(row.NodeID + "\x00" + row.Name)
		rows[i] = row
	}
	slices.SortFunc(rows, func(a, b discoveryRow) int { return strings.Compare(a.NodeID, b.NodeID) })
	return rows
}

// At most maxHandlerConcurrency leases are present. Never hold the lease lock
// while sorting, searching or writing a response.
func (a *Adapter) discoverySnapshot(id string) *discoverySnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.closed {
		for _, lease := range a.watching {
			if lease.discoveryID == id {
				return lease.snapshot.Load()
			}
		}
	}
	return nil
}

type discoveryPage struct {
	List  []discoveryRow `json:"list"`
	Total int            `json:"total"`
}

func (snapshot *discoverySnapshot) page(page, size int, search string) discoveryPage {
	rows := snapshot.rows()
	start := (page - 1) * size
	if search == "" {
		return discoveryPage{List: rows[min(start, len(rows)):min(start+size, len(rows))], Total: len(rows)}
	}
	result := discoveryPage{List: make([]discoveryRow, 0, size)}
	term := strings.ToLower(search)
	for _, row := range rows {
		if !strings.Contains(row.search, term) {
			continue
		}
		if result.Total >= start && len(result.List) < size {
			result.List = append(result.List, row)
		}
		result.Total++
	}
	return result
}

func (a *Adapter) serveDiscoveryPoints(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("watchId")
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("size"))
	search := strings.TrimSpace(q.Get("search"))
	if !validDiscoveryID(id) || page < 1 || page > 100000 || size < 1 || size > 200 || utf8.RuneCountInString(search) > 256 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	snapshot := a.discoverySnapshot(id)
	if snapshot == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	result := snapshot.page(page, size, search)
	select {
	case <-snapshot.done:
		w.WriteHeader(http.StatusNotFound)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}
}
