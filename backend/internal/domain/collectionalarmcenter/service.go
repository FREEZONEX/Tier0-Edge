// Package collectionalarmcenter persists and delivers collection alarms for local points.
package collectionalarmcenter

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/connector"
	"backend/internal/repo"
)

const (
	notifySent       = "sent"
	notifySkipped    = "skipped"
	maxPageSize      = 100
	maxPage          = 1_000_000
	maxFilterIDBytes = 128
)

var alarmKinds = [...]string{
	collectionalarm.KindMissing, collectionalarm.KindQuality, collectionalarm.KindThreshold,
	collectionalarm.KindState, collectionalarm.KindRate, collectionalarm.KindStale,
	collectionalarm.KindFlat, collectionalarm.KindFrequency, collectionalarm.KindSourceWatch,
	collectionalarm.KindStreamExecution, collectionalarm.KindStreamWrite,
}

var ErrUnavailable = errors.New("local alarm storage unavailable")

// RecipientAccess revalidates current permissions for a specific alarm object.
type RecipientAccess func(ctx context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error)

type Service struct {
	languagePacks sync.Map // canonical language -> map[string]string, loaded on first delivery
	repo          *repo.CollectionAlarmRepo
	messages      *repo.NotifyMessageRepo
	access        RecipientAccess
	available     bool
	connectors    *connector.Service
}

// New uses the common database so alarm events and inbox messages
// can share a transaction.
func New(in any, access RecipientAccess) *Service {
	common := repo.GetCommonConn(in)
	return &Service{
		repo: repo.NewCollectionAlarmRepo(common), messages: repo.NewNotifyMessageRepo(common),
		access: access, available: common != nil,
	}
}

// SetConnectors is called during assembly before the delivery loops start.
func (s *Service) SetConnectors(c *connector.Service) {
	s.connectors = c
}

type ListFilter struct {
	Acknowledged *bool  `json:"acknowledged,omitempty"`
	Search       string `json:"search,omitempty"`
	Page         int    `json:"page,omitempty"`
	Size         int    `json:"size,omitempty"`
	InstanceID   string `json:"instanceId,omitempty"`
	State        string `json:"state,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Severity     string `json:"severity,omitempty"`
	SourceID     int64  `json:"sourceId,string,omitempty"`
	StreamID     int64  `json:"streamId,string,omitempty"`
	CollectionID string `json:"collectionId,omitempty"`
	RecordID     string `json:"recordId,omitempty"`
	Field        string `json:"field,omitempty"`
	From         int64  `json:"from,omitempty"`
	To           int64  `json:"to,omitempty"`
}

type ListResult struct {
	Items []Record `json:"items"`
	Page  int      `json:"page"`
	Size  int      `json:"size"`
	Total int64    `json:"total"`
}

type eventSnapshot struct {
	collectionalarm.Event
	ObjectName string `json:"objectName,omitempty"`
}

type Record struct {
	collectionalarm.Event
	NodeID          string `json:"nodeId"`
	ObjectName      string `json:"objectName,omitempty"`
	AcknowledgedAt  int64  `json:"acknowledgedAt,omitempty"`
	AcknowledgedBy  int64  `json:"acknowledgedBy,string,omitempty"`
	DeliveryState   string `json:"deliveryState"`
	NotifyMessageID int64  `json:"notificationMessageId,string,omitempty"`
	OpenedAt        int64  `json:"openedAt,omitempty"`
	ResolvedAt      int64  `json:"resolvedAt,omitempty"`
}

func (s *Service) ListLocal(ctx context.Context, filter ListFilter) (ListResult, error) {
	if filter.StreamID <= 0 {
		return ListResult{}, repo.ErrInvalidArgument
	}
	if !s.available {
		return ListResult{}, ErrUnavailable
	}
	if filter.Page < 0 || filter.Page > maxPage || filter.Size < 0 || filter.Size > maxPageSize ||
		!validOptionalFilterIDs(filter.Search, filter.InstanceID, filter.CollectionID, filter.RecordID, filter.Field) ||
		filter.From < 0 || filter.To < 0 || filter.To != 0 && filter.From > filter.To || filter.SourceID < 0 ||
		filter.State != "" && filter.State != collectionalarm.StateOpen && filter.State != collectionalarm.StateResolved ||
		filter.Kind != "" && !validKind(filter.Kind) || filter.Severity != "" && !validSeverity(filter.Severity) {
		return ListResult{}, repo.ErrInvalidArgument
	}
	if filter.Page == 0 {
		filter.Page = 1
	}
	if filter.Size == 0 {
		filter.Size = 20
	}
	rows, total, err := s.repo.ListRecords(ctx, repo.CollectionAlarmFilter{
		Acknowledged: filter.Acknowledged, Search: filter.Search,
		InstanceID: filter.InstanceID, State: filter.State, Kind: filter.Kind, Severity: filter.Severity,
		SourceID: optionalIDString(filter.SourceID), StreamID: optionalIDString(filter.StreamID),
		CollectionID: filter.CollectionID, RecordID: filter.RecordID, Field: filter.Field, From: filter.From, To: filter.To,
		Offset: (filter.Page - 1) * filter.Size, Limit: filter.Size,
	})
	if err != nil {
		return ListResult{}, err
	}
	result := ListResult{Items: make([]Record, 0, len(rows)), Page: filter.Page, Size: filter.Size, Total: total}
	for _, row := range rows {
		record, err := publicRecord(row)
		if err != nil {
			return ListResult{}, err
		}
		result.Items = append(result.Items, record)
	}
	return result, nil
}

func (s *Service) AcknowledgeLocal(ctx context.Context, streamID int64, instanceID string, userID int64) (Record, error) {
	if !s.available {
		return Record{}, ErrUnavailable
	}
	if streamID <= 0 || !validFilterID(instanceID) || userID <= 0 {
		return Record{}, repo.ErrInvalidArgument
	}
	if err := s.repo.AcknowledgeLocalPoint(ctx, streamID, instanceID, userID, time.Now().UnixMilli()); err != nil {
		return Record{}, err
	}
	result, err := s.ListLocal(ctx, ListFilter{StreamID: streamID, InstanceID: instanceID})
	if err != nil {
		return Record{}, err
	}
	if len(result.Items) == 0 {
		return Record{}, repo.ErrNotFound
	}
	return result.Items[0], nil
}

func publicRecord(row repo.CollectionAlarmRecord) (Record, error) {
	result := Record{
		AcknowledgedAt: row.AcknowledgedAt, AcknowledgedBy: row.AcknowledgedBy,
		DeliveryState: row.NotifyState, OpenedAt: row.OpenedAt,
	}
	if row.State == collectionalarm.StateResolved {
		result.ResolvedAt = row.OccurredAt
	}
	var snapshot eventSnapshot
	err := json.Unmarshal(row.EventData, &snapshot)
	result.Event, result.ObjectName = snapshot.Event, snapshot.ObjectName
	if row.ResolvedReason != "" {
		result.Reason = row.ResolvedReason
	}
	result.State = row.State
	result.Rule.LocalAudience, result.Rule.FleetAudience = "", ""
	return result, err
}

func validFilterID(value string) bool {
	return value != "" && len(value) <= maxFilterIDBytes && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n\t")
}

func validOptionalFilterIDs(values ...string) bool {
	for _, value := range values {
		if value != "" && !validFilterID(value) {
			return false
		}
	}
	return true
}

func optionalIDString(value int64) string {
	if value == 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

func validSeverity(severity string) bool { return severity == "warning" || severity == "critical" }

func validKind(kind string) bool { return slices.Contains(alarmKinds[:], kind) }
