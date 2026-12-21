// Package collectionalarmcenter persists and delivers collection alarms on Fleet Center.
package collectionalarmcenter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/connector"
	"backend/internal/repo"

	"gorm.io/gorm"
)

const (
	maxEvents      = 100
	maxPageSize    = 100
	maxPage        = 1_000_000
	maxNodeIDBytes = 128
)

var ErrUnavailable = errors.New("collection alarm center storage unavailable")

// RecipientAccess revalidates current Center permissions for a specific alarm object.
type RecipientAccess func(ctx context.Context, nodeID string, binding collectionalarm.Binding, userID int64) (bool, error)

type Service struct {
	languagePacks sync.Map // canonical language -> map[string]string, loaded on first delivery
	repo          *repo.CollectionAlarmRepo
	messages      *repo.NotifyMessageRepo
	access        RecipientAccess
	available     bool
	connectors    *connector.Service
	centerHost    bool
}

// New uses the Center platform connection so alarm events and inbox messages
// can share a transaction.
func New(in any, access RecipientAccess) *Service {
	common := repo.GetCommonConn(in)
	return &Service{
		repo: repo.NewCollectionAlarmRepo(common), messages: repo.NewNotifyMessageRepo(common),
		access: access, available: common != nil,
	}
}

// SetConnectors is called during assembly before the delivery loops start.
func (s *Service) SetConnectors(c *connector.Service, centerHost bool) {
	s.connectors, s.centerHost = c, centerHost
}

type stagedEvent struct {
	value  collectionalarm.Event
	data   []byte
	digest string
}

// Ingest returns the supplied event IDs only after the platform transaction commits.
// nodeID must be the authenticated Fleet producer, never a value from the event.
func (s *Service) Ingest(ctx context.Context, nodeID string, events []collectionalarm.Event) ([]string, error) {
	if !s.available {
		return nil, ErrUnavailable
	}
	if !validNodeID(nodeID) {
		return nil, repo.ErrInvalidArgument
	}
	return s.ingest(ctx, nodeID, events)
}

// IngestLocal accepts only unassigned events from this installation's evaluator.
// The empty producer identity is internal and is never accepted by Fleet Ingest.
// Explicit local point audiences have their separate DeliverLocal receipt.
func (s *Service) IngestLocal(ctx context.Context, events []collectionalarm.Event) ([]string, error) {
	if !s.available {
		return nil, ErrUnavailable
	}
	for _, event := range events {
		if event.Target != "" || event.Rule.LocalAudience != "" || event.Rule.FleetAudience != "" {
			return nil, repo.ErrInvalidArgument
		}
	}
	return s.ingest(ctx, "", events)
}

func (s *Service) ingest(ctx context.Context, nodeID string, events []collectionalarm.Event) ([]string, error) {
	if len(events) == 0 || len(events) > maxEvents {
		return nil, repo.ErrInvalidArgument
	}
	staged := make([]stagedEvent, 0, len(events))
	ack := make([]string, 0, len(events))
	for _, value := range events {
		if value.Rule.LocalAudience != "" || value.Validate() != nil || value.Sequence > math.MaxInt64 || (value.State == collectionalarm.StateOpen) != (value.ID == value.InstanceID) {
			return nil, repo.ErrInvalidArgument
		}
		data, err := json.Marshal(value)
		if err != nil {
			return nil, repo.ErrInvalidArgument
		}
		digest := sha256.Sum256(data)
		staged = append(staged, stagedEvent{value: value, data: data, digest: hex.EncodeToString(digest[:])})
		ack = append(ack, value.ID)
	}
	sort.SliceStable(staged, func(i, j int) bool {
		a, b := staged[i].value, staged[j].value
		if a.InstanceID == b.InstanceID {
			return a.Sequence < b.Sequence
		}
		return a.InstanceID < b.InstanceID
	})
	now := time.Now().UnixMilli()
	err := s.repo.Transaction(ctx, func(tx *gorm.DB) error {
		store := repo.NewCollectionAlarmRepo(tx)
		config, err := readNotification(ctx, store, repo.NewNotifyMessageRepo(tx))
		if err != nil {
			return err
		}
		var locked string
		for _, event := range staged {
			if event.value.InstanceID != locked {
				locked = event.value.InstanceID
				if err := store.LockInstance(ctx, nodeID, locked); err != nil {
					return err
				}
			}
			if err := s.ingestEvent(ctx, tx, store, nodeID, event, config, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ack, nil
}

func (s *Service) ingestEvent(ctx context.Context, tx *gorm.DB, store *repo.CollectionAlarmRepo, nodeID string, event stagedEvent, config Notification, now int64) error {
	value := event.value
	current, err := store.Record(ctx, nodeID, value.InstanceID)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return err
	}
	if current.Sequence != 0 {
		var history collectionalarm.Event
		if err := json.Unmarshal(current.EventData, &history); err != nil {
			return err
		}
		if current.RuleID != value.Rule.ID || current.Kind != value.Rule.Kind || history.Rule.Revision != value.Rule.Revision || history.Rule.Binding != value.Rule.Binding {
			return repo.ErrConflict
		}
	}
	newer := value.Sequence > current.Sequence
	if newer && current.State == collectionalarm.StateResolved {
		return repo.ErrConflict
	}
	notifyState := notifySkipped
	if newer && config.matches(value) {
		notifyState = notifyPending
	}
	inserted, err := store.InsertEvent(ctx, repo.CollectionAlarmEvent{
		NodeID: nodeID, EventID: value.ID, InstanceID: value.InstanceID, Sequence: value.Sequence,
		Digest: event.digest, EventData: event.data, ReceivedAt: now, NotifyState: notifyState,
	})
	if err != nil {
		return err
	}
	if !inserted {
		existing, err := store.FindEvent(ctx, nodeID, value.ID)
		if errors.Is(err, repo.ErrNotFound) || err == nil && existing.Digest != event.digest {
			return repo.ErrConflict
		}
		return err
	}
	if !newer {
		return nil
	}
	// Every local point has its own durable receipt, even if it also
	// appears in the Center's history. Queue that transition only there.
	if nodeID != "" || !value.Rule.IsPoint() {
		if err := s.queueAlarm(ctx, tx, nodeID, value, "", config); err != nil {
			return err
		}
	}
	return store.SaveRecord(ctx, repo.CollectionAlarmRecord{
		NodeID: nodeID, InstanceID: value.InstanceID, EventID: value.ID, Sequence: value.Sequence,
		RuleID: value.Rule.ID, Kind: value.Rule.Kind, Severity: value.Rule.Severity, State: value.State,
		OccurredAt: value.OccurredAt, EventData: event.data,
	})
}

type RecordAccess struct {
	Streams         bool
	Sources         bool
	HiddenStreamIDs []string
}

type ListFilter struct {
	Acknowledged *bool         `json:"acknowledged,omitempty"`
	Search       string        `json:"search,omitempty"`
	Page         int           `json:"page,omitempty"`
	Size         int           `json:"size,omitempty"`
	InstanceID   string        `json:"instanceId,omitempty"`
	State        string        `json:"state,omitempty"`
	Kind         string        `json:"kind,omitempty"`
	Severity     string        `json:"severity,omitempty"`
	SourceID     int64         `json:"sourceId,string,omitempty"`
	StreamID     int64         `json:"streamId,string,omitempty"`
	CollectionID string        `json:"collectionId,omitempty"`
	RecordID     string        `json:"recordId,omitempty"`
	Field        string        `json:"field,omitempty"`
	From         int64         `json:"from,omitempty"`
	To           int64         `json:"to,omitempty"`
	Access       *RecordAccess `json:"-"`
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

func (s *Service) List(ctx context.Context, nodeID string, filter ListFilter) (ListResult, error) {
	if !validNodeID(nodeID) {
		return ListResult{}, repo.ErrInvalidArgument
	}
	return s.list(ctx, nodeID, filter)
}

func (s *Service) ListLocal(ctx context.Context, filter ListFilter) (ListResult, error) {
	if filter.StreamID <= 0 {
		return ListResult{}, repo.ErrInvalidArgument
	}
	return s.list(ctx, "", filter)
}

func (s *Service) AcknowledgeLocal(ctx context.Context, streamID int64, instanceID string, userID int64) (Record, error) {
	if !s.available {
		return Record{}, ErrUnavailable
	}
	if streamID <= 0 || !validNodeID(instanceID) || userID <= 0 {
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

func (s *Service) list(ctx context.Context, nodeID string, filter ListFilter) (ListResult, error) {
	if !s.available {
		return ListResult{}, ErrUnavailable
	}
	if filter.Page < 0 || filter.Page > maxPage || filter.Size < 0 || filter.Size > maxPageSize ||
		!validOptionalFilterIDs(filter.Search, filter.InstanceID, filter.CollectionID, filter.RecordID, filter.Field) ||
		filter.From < 0 || filter.To < 0 || filter.To != 0 && filter.From > filter.To || filter.SourceID < 0 || filter.StreamID < 0 ||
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
	var access *repo.CollectionAlarmAccess
	if filter.Access != nil {
		access = &repo.CollectionAlarmAccess{
			Streams:         filter.Access.Streams,
			Sources:         filter.Access.Sources,
			HiddenStreamIDs: filter.Access.HiddenStreamIDs,
		}
	}
	rows, total, err := s.repo.ListRecords(ctx, repo.CollectionAlarmFilter{
		Acknowledged: filter.Acknowledged, Search: filter.Search,
		NodeID: nodeID, InstanceID: filter.InstanceID, State: filter.State, Kind: filter.Kind, Severity: filter.Severity,
		SourceID: optionalIDString(filter.SourceID), StreamID: optionalIDString(filter.StreamID),
		CollectionID: filter.CollectionID, RecordID: filter.RecordID, Field: filter.Field, From: filter.From, To: filter.To,
		Offset: (filter.Page - 1) * filter.Size, Limit: filter.Size, Access: access,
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

func (s *Service) Record(ctx context.Context, nodeID, instanceID string) (Record, error) {
	if !s.available {
		return Record{}, ErrUnavailable
	}
	if !validNodeID(nodeID) || !validNodeID(instanceID) {
		return Record{}, repo.ErrInvalidArgument
	}
	row, err := s.repo.Record(ctx, nodeID, instanceID)
	if err != nil {
		return Record{}, err
	}
	return publicRecord(row)
}

func (s *Service) Acknowledge(ctx context.Context, nodeID, instanceID string, userID int64) (Record, error) {
	if !s.available {
		return Record{}, ErrUnavailable
	}
	if userID <= 0 || !validNodeID(nodeID) || !validNodeID(instanceID) {
		return Record{}, repo.ErrInvalidArgument
	}
	row, err := s.repo.Acknowledge(ctx, nodeID, instanceID, userID, time.Now().UnixMilli())
	if err != nil {
		return Record{}, err
	}
	return publicRecord(row)
}

func publicRecord(row repo.CollectionAlarmRecord) (Record, error) {
	result := Record{
		NodeID: row.NodeID, AcknowledgedAt: row.AcknowledgedAt, AcknowledgedBy: row.AcknowledgedBy,
		DeliveryState: row.NotifyState, NotifyMessageID: row.NotifyMessageID, OpenedAt: row.OpenedAt,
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

func validNodeID(value string) bool {
	return value != "" && len(value) <= maxNodeIDBytes && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n\t")
}

func validOptionalFilterIDs(values ...string) bool {
	for _, value := range values {
		if value != "" && !validNodeID(value) {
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
