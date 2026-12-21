package collectionalarmcenter

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/connector"
	"backend/internal/domain/notify"
	"backend/internal/i18n"
	"backend/internal/repo"

	"gorm.io/gorm"
)

func (s *Service) queueAlarm(ctx context.Context, tx *gorm.DB, node string, event collectionalarm.Event, name string, config Notification) error {
	if s.connectors == nil || !config.matchesTransition(event) {
		return nil
	}
	if node != "" && event.Rule.FleetAudience != "" {
		custom, err := loadAudience(ctx, repo.NewCollectionAlarmRepo(tx), node, event.Rule)
		if err != nil {
			return err
		}
		config.ConnectorIDs = custom.ConnectorIDs
	}
	return s.connectors.QueueAlarm(ctx, tx, node, event.ID, config.ConnectorIDs, func() (connector.Message, error) {
		labels, err := s.alarmLabels(i18n.ConfiguredLanguage())
		if err != nil {
			return connector.Message{}, err
		}
		msg := inboxMessage(node, event, labels, name)
		if node == "" {
			if !event.Rule.IsPoint() {
				stream, source := event.Rule.Owner()
				if stream > 0 {
					msg.Content += fmt.Sprintf(" · Stream #%d", stream)
				} else {
					msg.Content += fmt.Sprintf(" · Source #%d", source)
				}
			}
			msg.Content += " · " + time.UnixMilli(event.OccurredAt).UTC().Format(time.RFC3339)
		}
		return connector.Message{
			Title: msg.Title + " · " + event.Rule.Severity, Content: msg.Content,
			Severity: event.Rule.Severity, Timestamp: event.OccurredAt,
		}, nil
	})
}

// The message text and recipient links are committed with the event receipt.
// Each language shares one message. The receipt references the first delivered copy.
func (s *Service) sendAlarmMessages(ctx context.Context, tx *gorm.DB, nodeID string, event collectionalarm.Event, recipients []int64, pointName string) (int64, error) {
	groups, err := notify.RecipientsByLanguage(ctx, tx, recipients)
	if err != nil {
		return 0, err
	}
	var firstID int64
	for _, lang := range slices.Sorted(maps.Keys(groups)) {
		labels, err := s.alarmLabels(lang)
		if err != nil {
			return 0, err
		}
		msg := inboxMessage(nodeID, event, labels, pointName)
		if err := repo.NewNotifyMessageRepo(tx).InsertTxWithUserMessages(tx, msg, groups[lang]); err != nil {
			return 0, err
		}
		if firstID == 0 {
			firstID = msg.ID
		}
	}
	return firstID, nil
}

func (s *Service) alarmLabels(lang string) (map[string]string, error) {
	if cached, ok := s.languagePacks.Load(lang); ok {
		return cached.(map[string]string), nil
	}
	labels, err := i18n.ReadLabels(lang, "fleet.alarm.notice.", append([]string{"open", "resolved", "site"}, alarmKinds[:]...)...)
	if err != nil {
		return nil, err
	}
	s.languagePacks.Store(lang, labels)
	return labels, nil
}

func inboxMessage(nodeID string, event collectionalarm.Event, labels map[string]string, pointName string) *repo.NotifyMessage {
	msg := &repo.NotifyMessage{
		Type: notify.TypeInbox, GroupCode: notify.DefaultGroupCode, Title: labels[event.State],
		Source: notify.MessageSourceSystem, Mode: notify.ModeLive, SenderType: notify.SenderTypeOther,
	}
	kind := labels[event.Rule.Kind]
	if nodeID == "" {
		b := event.Rule.Binding
		streamID, sourceID := event.Rule.Owner()
		query := url.Values{}
		msg.Content = kind
		if streamID > 0 {
			query.Set("view", "stream")
			query.Set("streamId", strconv.FormatInt(streamID, 10))
			if event.Rule.IsPoint() {
				if pointName == "" {
					pointName = pointLabel(b, nil)
				}
				msg.Content = pointName + " · " + kind
				if event.Rule.Kind == collectionalarm.KindThreshold && event.Value != nil {
					v := *event.Value
					condition := strconv.FormatFloat(v, 'f', -1, 64)
					if high := event.Rule.High; high != nil && v > *high {
						condition += " > " + strconv.FormatFloat(*high, 'f', -1, 64)
					} else if low := event.Rule.Low; low != nil && v < *low {
						condition += " < " + strconv.FormatFloat(*low, 'f', -1, 64)
					}
					msg.Content = pointName + " · " + strings.TrimSpace(condition+" "+b.Unit)
				}
				query.Set("tab", "alarms")
				query.Set("alarmInstanceId", event.InstanceID)
			}
		} else {
			query.Set("view", "source")
			query.Set("sourceId", strconv.FormatInt(sourceID, 10))
		}
		msg.Link = "/connect?" + query.Encode()
	} else {
		msg.Content = fmt.Sprintf("%s %s · %s · %s", labels["site"], nodeID, kind, time.UnixMilli(event.OccurredAt).UTC().Format(time.RFC3339))
		query := url.Values{"tab": {"alarms"}, "instanceId": {event.InstanceID}}
		msg.Link = "/edge-connection/nodes/" + url.PathEscape(nodeID) + "?" + query.Encode()
	}
	return msg
}

// Read display metadata only when a transition is delivered, never on the sampling path.
func localPointName(ctx context.Context, b collectionalarm.Binding) string {
	if repo.GetUnsConn(ctx) == nil {
		return pointLabel(b, nil)
	}
	stream, _ := repo.NewSourceStreamRepo(ctx).Stream(ctx, b.StreamID)
	record, _ := repo.NewUnsMetaRepo(ctx).Record(ctx, b.CollectionID, b.RecordID)
	var data map[string]any
	_ = json.Unmarshal(record.Data, &data)
	label := pointLabel(b, data)
	if stream.Name != "" {
		return stream.Name + " · " + label
	}
	return label
}

func pointLabel(b collectionalarm.Binding, data map[string]any) string {
	name := b.RecordID
	for _, key := range []string{"name", "displayName", "title", "tagCode", "nodeId", "address", "alias"} {
		if v, ok := data[key].(string); ok && strings.TrimSpace(v) != "" {
			name = strings.Join(strings.Fields(v), " ")
			break
		}
	}
	if len(name) == 64 && strings.Trim(name, "0123456789abcdefABCDEF") == "" {
		name = name[:8] + "…"
	}
	if b.Field != "" && b.Field != "value" && name != b.Field {
		name += " · " + b.Field
	}
	return name
}
