package sourcestream

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"backend/internal/repo"
)

type DiscoveryPoint struct {
	NodeID       string `json:"nodeId"`
	NamespaceURI string `json:"namespaceUri"`
	Name         string `json:"name"`
	DataType     string `json:"dataType,omitempty"`
	Unit         string `json:"unit,omitempty"`
}

type DiscoveryPointPage struct {
	ActiveVersion string           `json:"activeVersion"`
	Available     bool             `json:"available"`
	Total         int              `json:"total"`
	List          []DiscoveryPoint `json:"list"`
}

type discoveryTarget struct {
	streamID, versionID int64
	entryID             string
}

type discoveryKey struct{}
type discoveryScope struct {
	service *Service
	targets []ExecutionRef
}
type DiscoveryPointReader func(ctx context.Context, page, size int, search string) (DiscoveryPointPage, error)

type discoveryBinding struct {
	read DiscoveryPointReader
}

// Bind once per consumer, including consumers joining an existing shared watch.
// A late teardown must never remove a replacement reader for the same entry.
func BindDiscoveryPoints(ctx context.Context, read DiscoveryPointReader) func() {
	scope, ok := ctx.Value(discoveryKey{}).(discoveryScope)
	if !ok || ctx.Err() != nil {
		return func() {}
	}
	readers := &scope.service.discoveryReaders
	binding := &discoveryBinding{read: read}
	for _, ref := range scope.targets {
		readers.Store(discoveryTarget{ref.StreamID, ref.VersionID, ref.EntryID}, binding)
	}
	return func() {
		for _, ref := range scope.targets {
			readers.CompareAndDelete(discoveryTarget{ref.StreamID, ref.VersionID, ref.EntryID}, binding)
		}
	}
}

func (s *Service) ListDiscoveryPoints(ctx context.Context, streamID int64, activeVersion, entryID string, page, size int, search string) (DiscoveryPointPage, error) {
	empty := DiscoveryPointPage{ActiveVersion: activeVersion, List: []DiscoveryPoint{}}
	if repo.StreamHidden(ctx, streamID) {
		return empty, ErrForbidden
	}
	version, err := strconv.ParseInt(activeVersion, 10, 64)
	search = strings.TrimSpace(search)
	if err != nil || version <= 0 || strconv.FormatInt(version, 10) != activeVersion || streamID <= 0 ||
		strings.TrimSpace(entryID) == "" || page < 1 || page > 100000 || size < 1 || size > 200 || utf8.RuneCountInString(search) > 256 {
		return empty, repo.ErrInvalidArgument
	}
	stream, err := repo.NewSourceStreamRepo(ctx).Stream(ctx, streamID)
	if err != nil {
		return empty, err
	}
	if stream.ActiveVersion != version {
		return empty, repo.ErrConflict
	}
	key := discoveryTarget{streamID, version, entryID}
	reader, found := s.discoveryReaders.Load(key)
	if !found || stream.Status != "enabled" {
		return empty, nil
	}
	query, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result, err := reader.(*discoveryBinding).read(query, page, size, search)
	if err != nil {
		return empty, err
	}
	if current, _ := s.discoveryReaders.Load(key); current != reader || !result.Available {
		return empty, nil
	}
	result.ActiveVersion = activeVersion
	return result, nil
}
