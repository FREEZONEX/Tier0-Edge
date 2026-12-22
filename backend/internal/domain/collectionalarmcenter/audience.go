package collectionalarmcenter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/connector"
	"backend/internal/domain/notify"
	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Bind a directory's choice to the actual point and rule kind. A peer cannot
// use another node's or another point's reference to address users here.
func audienceScope(node string, r collectionalarm.Rule) string {
	b := r.Binding
	raw, _ := json.Marshal([]any{node, b.StreamID, b.EntryID, b.CollectionID, b.RecordID, b.Field, r.Kind})
	return string(raw)
}

func validateRecipients(ctx context.Context, users, groups, connectors []string, title, body string) error {
	if len(users)+len(groups)+len(connectors) > notify.MaxConfiguredRecipients {
		return repo.ErrInvalidArgument
	}
	if (title != "" || body != "") && (len(connectors) == 0 || connector.ValidateAlarmTemplates(title, body) != nil) {
		return repo.ErrInvalidArgument
	}
	if err := notify.ValidateRecipients(users, groups); err != nil || len(connectors) == 0 {
		return err
	}
	for _, id := range connectors {
		if uuid.Validate(id) != nil {
			return repo.ErrInvalidArgument
		}
	}
	ids := uniqueSorted(connectors)
	rows, err := repo.NewConnectorRepo(ctx).EnabledByIDs(ctx, ids)
	if err != nil {
		return err
	}
	if len(rows) != len(ids) {
		return repo.ErrInvalidArgument
	}
	return nil
}

func PrepareAudience(ctx context.Context, node string, r collectionalarm.Rule, selection *collectionalarm.Recipients) (*string, error) {
	if selection == nil {
		return nil, nil
	}
	b := r.Binding
	if b.StreamID <= 0 || b.CollectionID == "" || b.RecordID == "" || !validKind(r.Kind) || r.Kind == collectionalarm.KindSourceWatch || r.Kind == collectionalarm.KindStreamExecution || r.Kind == collectionalarm.KindStreamWrite {
		return nil, repo.ErrInvalidArgument
	}
	key := ""
	count := len(selection.UserIDs) + len(selection.GroupIDs) + len(selection.ConnectorIDs)
	switch selection.Mode {
	case "inherit":
		if count != 0 || selection.TitleTemplate != "" || selection.MessageTemplate != "" {
			return nil, repo.ErrInvalidArgument
		}
		return &key, nil
	case "custom":
		if count == 0 {
			return nil, repo.ErrInvalidArgument
		}
		if err := validateRecipients(ctx, selection.UserIDs, selection.GroupIDs, selection.ConnectorIDs, selection.TitleTemplate, selection.MessageTemplate); err != nil {
			return nil, err
		}
	default:
		return nil, repo.ErrInvalidArgument
	}
	data, _ := json.Marshal(collectionalarm.Recipients{
		Mode: "custom", UserIDs: uniqueSorted(selection.UserIDs), GroupIDs: uniqueSorted(selection.GroupIDs),
		ConnectorIDs:  uniqueSorted(selection.ConnectorIDs),
		TitleTemplate: selection.TitleTemplate, MessageTemplate: selection.MessageTemplate,
	})
	scope := audienceScope(node, r)
	key = fmt.Sprintf("%x", sha256.Sum256([]byte(scope+string(data))))
	return &key, repo.SavePointAlarmAudience(ctx, repo.PointAlarmAudience{ID: key, Scope: scope, Recipients: data})
}

func LoadAudiences(ctx context.Context, node string, rules []collectionalarm.Rule) error {
	return loadAudiences(ctx, repo.NewCollectionAlarmRepo(ctx), node, rules)
}

// A missing or out-of-scope custom audience must never fall back to platform defaults.
func loadAudience(ctx context.Context, store *repo.CollectionAlarmRepo, node string, rule collectionalarm.Rule) (collectionalarm.Recipients, error) {
	rules := []collectionalarm.Rule{rule}
	if err := loadAudiences(ctx, store, node, rules); err != nil {
		return collectionalarm.Recipients{}, err
	}
	if selected := rules[0].Recipients; selected != nil && selected.Mode == "custom" {
		return *selected, nil
	}
	return collectionalarm.Recipients{}, nil
}

func loadAudiences(ctx context.Context, store *repo.CollectionAlarmRepo, node string, rules []collectionalarm.Rule) error {
	keys := make([]string, 0)
	for _, r := range rules {
		if key := audienceKey(node, r); key != "" {
			keys = append(keys, key)
		}
	}
	rows, err := store.PointAlarmAudiences(ctx, keys)
	if err != nil {
		return err
	}
	for i := range rules {
		r := &rules[i]
		key := audienceKey(node, *r)
		r.Recipients = nil
		if row, ok := rows[key]; ok && row.Scope == audienceScope(node, *r) {
			if err := json.Unmarshal(row.Recipients, &r.Recipients); err != nil {
				return err
			}
		}
		r.LocalAudience, r.FleetAudience = "", ""
	}
	return nil
}

func audienceKey(node string, r collectionalarm.Rule) string {
	if node == "" {
		return r.LocalAudience
	}
	return r.FleetAudience
}

func (s *Service) DeliverLocal(ctx context.Context, event collectionalarm.Event) error {
	if !event.Rule.IsPoint() {
		return repo.ErrInvalidArgument
	}
	streamID := event.Rule.Binding.StreamID
	if event.State == collectionalarm.StateResolved {
		return repo.ResolveLocalPointAlarm(ctx, streamID, event.InstanceID, event.OccurredAt, event.Reason)
	}
	if event.State != collectionalarm.StateOpen || event.ID != event.InstanceID {
		return repo.ErrInvalidArgument
	}
	recipients, err := loadAudience(ctx, s.repo, "", event.Rule)
	if err != nil {
		return err
	}
	var ids []int64
	if len(recipients.UserIDs)+len(recipients.GroupIDs) > 0 {
		if s.access == nil {
			return ErrUnavailable
		}
		ids, err = notify.ResolveRecipients(ctx, s.messages, recipients.UserIDs, recipients.GroupIDs, 0, func(id int64) (bool, error) {
			return s.access(ctx, "", event.Rule.Binding, id)
		})
		if err != nil {
			return err
		}
	}
	point := localPointMetadata(ctx, event.Rule.Binding)
	name := point.label(event.Rule.Binding)
	snapshot := event
	snapshot.Rule.LocalAudience, snapshot.Rule.FleetAudience, snapshot.Rule.Recipients, snapshot.Target = "", "", nil, ""
	data, err := json.Marshal(eventSnapshot{snapshot, name})
	if err != nil {
		return err
	}
	row := repo.CollectionAlarmRecord{InstanceID: event.ID, OpenedAt: event.OccurredAt, EventData: data, NotifyState: notifySkipped}
	if len(ids) > 0 {
		row.NotifyState = notifySent
	}
	return repo.DeliverLocalPointAlarm(ctx, row, streamID, func(tx *gorm.DB) error {
		if s.connectors != nil && len(recipients.ConnectorIDs) > 0 {
			if err := s.queueAlarm(ctx, tx, event, point, recipients); err != nil {
				return err
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return s.sendAlarmMessages(ctx, tx, event, ids, name)
	})
}

func uniqueSorted(values []string) []string {
	result := append([]string{}, values...)
	slices.Sort(result)
	return slices.Compact(result)
}
