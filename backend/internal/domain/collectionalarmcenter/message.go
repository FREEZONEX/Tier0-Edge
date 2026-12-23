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
	"backend/internal/domain/common"
	"backend/internal/domain/connector"
	"backend/internal/domain/notify"
	"backend/internal/i18n"
	"backend/internal/repo"

	"gorm.io/gorm"
)

func (s *Service) queueAlarm(ctx context.Context, tx *gorm.DB, event collectionalarm.Event, point pointMetadata, config collectionalarm.Recipients) error {
	return s.connectors.QueueAlarm(ctx, tx, "", event.ID, config.ConnectorIDs, func() (connector.Message, error) {
		labels, err := s.alarmLabels(i18n.ConfiguredLanguage())
		if err != nil {
			return connector.Message{}, err
		}
		var name string
		if point.name != "" {
			if metadataText(point.name) == "" {
				point.name = pointName(event.Rule.Binding, nil)
			}
			name = point.label(event.Rule.Binding)
		}
		msg := inboxMessage(event, labels, name)
		msg.Content += " · " + time.UnixMilli(event.OccurredAt).UTC().Format(time.RFC3339)
		result := connector.Message{
			Title: msg.Title + " · " + event.Rule.Severity, Content: msg.Content,
			Severity: event.Rule.Severity, Timestamp: event.OccurredAt,
		}
		fillAlarmFields(&result, event, point)
		return connector.RenderAlarmMessage(result, config.TitleTemplate, config.MessageTemplate), nil
	})
}

func (s *Service) sendAlarmMessages(ctx context.Context, tx *gorm.DB, event collectionalarm.Event, recipients []int64, pointName string) error {
	groups, err := notify.RecipientsByLanguage(ctx, tx, recipients)
	if err != nil {
		return err
	}
	for _, lang := range slices.Sorted(maps.Keys(groups)) {
		labels, err := s.alarmLabels(lang)
		if err != nil {
			return err
		}
		msg := inboxMessage(event, labels, pointName)
		if err := repo.NewNotifyMessageRepo(tx).InsertTxWithUserMessages(tx, msg, groups[lang]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) alarmLabels(lang string) (map[string]string, error) {
	if cached, ok := s.languagePacks.Load(lang); ok {
		return cached.(map[string]string), nil
	}
	labels, err := i18n.ReadLabels(lang, "fleet.alarm.notice.", append([]string{"open", "resolved"}, alarmKinds[:]...)...)
	if err != nil {
		return nil, err
	}
	s.languagePacks.Store(lang, labels)
	return labels, nil
}

func inboxMessage(event collectionalarm.Event, labels map[string]string, pointName string) *repo.NotifyMessage {
	msg := &repo.NotifyMessage{
		Type: notify.TypeInbox, GroupCode: notify.DefaultGroupCode, Title: labels[event.State],
		Source: notify.MessageSourceSystem, Mode: notify.ModeLive, SenderType: notify.SenderTypeOther,
	}
	kind := labels[event.Rule.Kind]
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
	return msg
}

type pointMetadata struct {
	name, stream, device, unit string
}

func localStreamName(ctx context.Context, id int64) string {
	if id == 0 || repo.GetUnsConn(ctx) == nil {
		return ""
	}
	stream, _ := repo.NewSourceStreamRepo(ctx).Stream(ctx, id)
	return stream.Name
}

// Read display metadata only when a transition is delivered, never on the sampling path.
func localPointMetadata(ctx context.Context, b collectionalarm.Binding) pointMetadata {
	if repo.GetUnsConn(ctx) == nil {
		return pointMetadata{name: pointName(b, nil)}
	}
	record, _ := repo.NewUnsMetaRepo(ctx).Record(ctx, b.CollectionID, b.RecordID)
	var data map[string]any
	_ = json.Unmarshal(record.Data, &data)
	device := metadataText(data["deviceName"])
	if device == "" {
		nested, _ := data["device"].(map[string]any)
		device = metadataText(nested["name"])
	}
	return pointMetadata{
		name: pointName(b, data), stream: localStreamName(ctx, b.StreamID),
		device: device, unit: metadataText(data["unit"]),
	}
}

// Record attributes can be arbitrary JSON. Only short, single-line text
// belongs in a notification, whose encrypted payload is bounded.
func metadataText(value any) string {
	text, ok := value.(string)
	if !ok || common.ExceedMaxLength(text, common.DisplayNameMaxLen) {
		return ""
	}
	return strings.Join(strings.Fields(text), " ")
}

func pointLabel(b collectionalarm.Binding, data map[string]any) string {
	return pointMetadata{name: pointName(b, data)}.label(b)
}

func pointName(b collectionalarm.Binding, data map[string]any) string {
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
	return name
}

func (p pointMetadata) label(b collectionalarm.Binding) string {
	name := p.name
	if b.Field != "" && b.Field != "value" && name != b.Field {
		name += " · " + b.Field
	}
	if p.stream != "" {
		return p.stream + " · " + name
	}
	return name
}

func fillAlarmFields(msg *connector.Message, event collectionalarm.Event, point pointMetadata) {
	b := event.Rule.Binding
	msg.DeviceName, msg.PointName, msg.StreamName = point.device, metadataText(point.name), point.stream
	if msg.PointName == "" {
		msg.PointName = pointName(b, nil)
	}
	msg.Unit = b.Unit
	// Rate, age and frequency deviations are not raw point readings.
	switch event.Rule.Kind {
	case collectionalarm.KindThreshold:
		if event.Value != nil {
			msg.Value = strconv.FormatFloat(*event.Value, 'f', -1, 64)
		}
		if limit := alarmThreshold(event); limit != nil {
			msg.Threshold = strconv.FormatFloat(*limit, 'f', -1, 64)
		}
		if msg.Unit == "" {
			msg.Unit = point.unit
		}
	case collectionalarm.KindState:
		if value, err := collectionalarm.DecodeStateValue(event.ObservedState); err == nil {
			msg.Value = fmt.Sprint(value)
		}
	}
}

// The evaluator records the same side on opening and normal recovery. A
// recovery reading can even be beyond the opposite bound, so only use a
// reading to disambiguate older opening events that lack a side.
func alarmThreshold(event collectionalarm.Event) *float64 {
	r := event.Rule
	switch event.Reason {
	case "high":
		return r.High
	case "low":
		return r.Low
	}
	if r.High == nil {
		return r.Low
	}
	if r.Low == nil {
		return r.High
	}
	if event.State == collectionalarm.StateOpen && event.Value != nil {
		if *event.Value > *r.High {
			return r.High
		}
		if *event.Value < *r.Low {
			return r.Low
		}
	}
	return nil
}
