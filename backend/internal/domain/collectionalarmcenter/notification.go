package collectionalarmcenter

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/notify"
	"backend/internal/repo"
	"gorm.io/gorm"
)

const (
	notifyPending         = "pending"
	notifySent            = "sent"
	notifySkipped         = "skipped"
	maxNotificationBatch  = 32
	defaultAlarmRecipient = "tier0"
)

var alarmKinds = [...]string{
	collectionalarm.KindMissing, collectionalarm.KindQuality, collectionalarm.KindThreshold,
	collectionalarm.KindState, collectionalarm.KindRate, collectionalarm.KindStale,
	collectionalarm.KindFlat, collectionalarm.KindFrequency, collectionalarm.KindSourceWatch,
	collectionalarm.KindStreamExecution, collectionalarm.KindStreamWrite,
}

type Notification struct {
	Revision     int64    `json:"revision"`
	UserIDs      []string `json:"userIds"`
	GroupIDs     []string `json:"groupIds"`
	ConnectorIDs []string `json:"connectorIds,omitempty"`
	Kinds        []string `json:"kinds"`
	Severities   []string `json:"severities"`
	OnOpen       bool     `json:"onOpen"`
	OnResolved   bool     `json:"onResolved"`
}

// The inbox scheduler tracks internal users only. Connector deliveries have
// independent outbox receipts and use the same transition filters.
func (n Notification) matches(event collectionalarm.Event) bool {
	return (len(n.UserIDs) > 0 || len(n.GroupIDs) > 0 || event.Rule.FleetAudience != "") && n.matchesTransition(event)
}

func (n Notification) matchesTransition(event collectionalarm.Event) bool {
	if event.State == collectionalarm.StateResolved && (event.Reason == "ruleDisabled" || event.Reason == "ruleChanged") {
		return false
	}
	if len(n.Kinds) > 0 && !slices.Contains(n.Kinds, event.Rule.Kind) ||
		len(n.Severities) > 0 && !slices.Contains(n.Severities, event.Rule.Severity) {
		return false
	}
	return event.State == collectionalarm.StateOpen && n.OnOpen ||
		event.State == collectionalarm.StateResolved && n.OnResolved
}

func (s *Service) GetNotification(ctx context.Context) (Notification, error) {
	if !s.available {
		return Notification{}, ErrUnavailable
	}
	return readNotification(ctx, s.repo, s.messages)
}

func readNotification(ctx context.Context, store *repo.CollectionAlarmRepo, messages *repo.NotifyMessageRepo) (Notification, error) {
	row, err := store.PlatformNotification(ctx)
	result := Notification{
		UserIDs: []string{}, GroupIDs: []string{}, Kinds: []string{}, Severities: []string{},
		OnOpen: true,
	}
	if errors.Is(err, repo.ErrNotFound) {
		userID, err := messages.FindActiveUserIDByUsername(ctx, defaultAlarmRecipient)
		if errors.Is(err, repo.ErrNotFound) {
			return result, nil
		}
		if err != nil {
			return Notification{}, err
		}
		result.UserIDs = []string{strconv.FormatInt(userID, 10)}
		return result, nil
	}
	if err != nil {
		return Notification{}, err
	}
	if err := json.Unmarshal(row.Config, &result); err != nil {
		return Notification{}, err
	}
	result.Revision = row.Revision
	return result, nil
}

func (s *Service) PutNotification(ctx context.Context, config Notification) (Notification, error) {
	if !s.available {
		return Notification{}, ErrUnavailable
	}
	if config.Revision < 0 || config.Revision == math.MaxInt64 ||
		len(config.Kinds) > len(alarmKinds) || len(config.Severities) > 2 {
		return Notification{}, repo.ErrInvalidArgument
	}
	if err := validateRecipients(ctx, config.UserIDs, config.GroupIDs, config.ConnectorIDs); err != nil {
		return Notification{}, err
	}
	for _, kind := range config.Kinds {
		if !validKind(kind) {
			return Notification{}, repo.ErrInvalidArgument
		}
	}
	for _, severity := range config.Severities {
		if !validSeverity(severity) {
			return Notification{}, repo.ErrInvalidArgument
		}
	}
	config.UserIDs = uniqueSorted(config.UserIDs)
	config.GroupIDs = uniqueSorted(config.GroupIDs)
	if len(config.ConnectorIDs) > 0 {
		config.ConnectorIDs = uniqueSorted(config.ConnectorIDs)
	}
	config.Kinds = uniqueSorted(config.Kinds)
	config.Severities = uniqueSorted(config.Severities)
	expected := config.Revision
	config.Revision++
	raw, err := json.Marshal(config)
	if err != nil {
		return Notification{}, err
	}
	updated, err := s.repo.SavePlatformNotification(ctx, config.Revision, raw, expected)
	if err != nil {
		return Notification{}, err
	}
	if !updated {
		return Notification{}, repo.ErrConflict
	}
	return config, nil
}

func validKind(kind string) bool { return slices.Contains(alarmKinds[:], kind) }

func uniqueSorted(values []string) []string {
	result := append([]string{}, values...)
	slices.Sort(result)
	return slices.Compact(result)
}

// DeliverPending is called by an isolated, bounded Center scheduler. A durable
// event is the idempotency key, while message and recipient links share its
// completion transaction. Recipients are authorized again at delivery time.
func (s *Service) DeliverPending(ctx context.Context) error {
	if !s.available || s.access == nil {
		return ErrUnavailable
	}
	rows, err := s.repo.PendingNotifications(ctx, time.Now().UnixMilli(), maxNotificationBatch)
	if err != nil {
		return err
	}
	var deliveryErr error
	for _, row := range rows {
		if ctx.Err() != nil {
			return errors.Join(deliveryErr, ctx.Err())
		}
		if err := s.deliver(ctx, row); err != nil {
			delay := time.Second << min(row.NotifyAttempts, 6)
			retryErr := s.repo.DeferNotification(ctx, row, time.Now().Add(delay).UnixMilli())
			deliveryErr = errors.Join(deliveryErr, err, retryErr)
		}
	}
	return deliveryErr
}

func (s *Service) deliver(ctx context.Context, row repo.CollectionAlarmEvent) error {
	var event collectionalarm.Event
	if err := json.Unmarshal(row.EventData, &event); err != nil {
		return err
	}
	config, err := s.GetNotification(ctx)
	if err != nil {
		return err
	}
	recipients, err := s.authorizedRecipients(ctx, row.NodeID, event, config)
	if err != nil {
		return err
	}
	var name string
	if len(recipients) > 0 && row.NodeID == "" && event.Rule.IsPoint() {
		name = localPointName(ctx, event.Rule.Binding)
	}
	return s.repo.Transaction(ctx, func(tx *gorm.DB) error {
		store := repo.NewCollectionAlarmRepo(tx)
		if _, err := store.LockNotification(ctx, row.NodeID, row.EventID); err != nil {
			if errors.Is(err, repo.ErrNotFound) {
				return nil
			}
			return err
		}
		messages := repo.NewNotifyMessageRepo(tx)
		current, err := readNotification(ctx, store, messages)
		if err != nil {
			return err
		}
		if current.Revision != config.Revision || !slices.Equal(current.UserIDs, config.UserIDs) {
			return repo.ErrConflict
		}
		if len(recipients) == 0 {
			return store.FinishNotification(ctx, row.NodeID, row.EventID, notifySkipped, 0)
		}
		messageID, err := s.sendAlarmMessages(ctx, tx, row.NodeID, event, recipients, name)
		if err != nil {
			return err
		}
		return store.FinishNotification(ctx, row.NodeID, row.EventID, notifySent, messageID)
	})
}

func (s *Service) authorizedRecipients(ctx context.Context, nodeID string, event collectionalarm.Event, config Notification) ([]int64, error) {
	if !config.matches(event) {
		return nil, nil
	}
	limit := notify.MaxConfiguredRecipients
	if event.Rule.FleetAudience != "" {
		custom, err := loadAudience(ctx, s.repo, nodeID, event.Rule)
		if err != nil || len(custom.UserIDs)+len(custom.GroupIDs) == 0 {
			return nil, err
		}
		config.UserIDs, config.GroupIDs = custom.UserIDs, custom.GroupIDs
		limit = 0
	}
	return notify.ResolveRecipients(ctx, s.messages, config.UserIDs, config.GroupIDs, limit, func(id int64) (bool, error) {
		return s.access(ctx, nodeID, event.Rule.Binding, id)
	})
}
