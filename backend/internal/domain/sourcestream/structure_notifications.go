package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/notify"
	"backend/internal/i18n"
	"backend/internal/infra/loglimit"
	"backend/internal/permission"
	"backend/internal/repo"
	"gorm.io/gorm"
)

var structureScanLog = loglimit.New("source_stream.structure_scan")

func (s *Service) StructureNotificationsLoop(ctx context.Context) {
	for ctx.Err() == nil {
		plans, err := s.Plans(ctx)
		if err != nil {
			structureScanLog.Errorf(ctx, "Could not load active Stream mappings for structure notifications")
		} else {
			for _, plan := range plans {
				if ctx.Err() != nil {
					return
				}
				if plan.Entry == nil || plan.Entry.Kind != "source-event" || len(plan.Definition.Extensions["structureNotifications"]) == 0 {
					continue
				}
				if err := s.scanStructureMapping(ctx, plan); err != nil && ctx.Err() == nil {
					structureScanLog.Errorf(ctx, "Structure scan incomplete for stream=%d source=%d", plan.StreamID, plan.SourceID)
				}
			}
		}
		timer := time.NewTimer(time.Minute)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) scanStructureMapping(ctx context.Context, plan ExecutionPlan) error {
	var mapping structureMapping
	if json.Unmarshal(plan.Definition.Extensions["structureNotifications"], &mapping) != nil || mapping.SourceID != strconv.FormatInt(plan.SourceID, 10) || mapping.EntryID != plan.EntryID {
		return nil
	}
	scanner, ok := s.runtime.(StructureScanner)
	if !ok {
		return ErrUnavailable
	}
	store := repo.NewSourceStreamRepo(ctx)
	source, err := store.Source(ctx, plan.SourceID)
	if err != nil {
		return err
	}
	if source.ConfigRevision != plan.SourceRevision || source.DesiredState == "disabled" {
		return nil
	}
	ctx = context.WithValue(ctx, watchConfigRevisionKey{}, source.ConfigRevision)
	def, credentials, revision, err := s.connection(ctx, plan.SourceID, nil)
	if err != nil {
		return err
	}
	if revision != source.Revision {
		return repo.ErrConflict
	}
	effective, err := plan.programWatchSource(def)
	if err != nil {
		return err
	}
	started := time.Now().UnixMicro()
	tags, err := scanner.ScanStructure(ctx, plan.SourceID, effective, credentials)
	if err != nil {
		return err
	}
	writable := map[string]bool{}
	for _, topic := range plan.Manifest.Topics {
		if topic.Access == "write" && topic.CollectionID != "" {
			writable[topic.CollectionID] = true
		}
	}
	observed := make(map[string]mappedTag, len(tags))
	for _, tag := range tags {
		if _, dup := observed[tag.Key]; dup || tag.Key == "" || tag.Signature == "" {
			return repo.ErrInvalidArgument
		}
		target := mapping.target(tag)
		if !tag.Matches || !writable[target] {
			target = ""
		}
		observed[tag.Key] = mappedTag{Name: tag.Name, Type: tag.Type, Signature: tag.Signature, Target: target}
	}
	stream, err := store.Stream(ctx, plan.StreamID)
	if err != nil {
		return err
	}
	if stream.ActiveVersion != plan.VersionID || stream.Status != "enabled" {
		return nil
	}
	return repo.UpdateSourceStructure(ctx, plan.StreamID, plan.SourceID, plan.VersionID, started, func(tx *gorm.DB, raw json.RawMessage) (json.RawMessage, error) {
		var previous map[string]mappedTag
		if raw != nil {
			if err := json.Unmarshal(raw, &previous); err != nil {
				return nil, err
			}
		}
		changes := compareStructure(previous, observed)
		if previous != nil && len(changes) > 0 {
			if err := s.sendStructureChanges(ctx, tx, plan, stream.Name, source.Name, mapping, changes); err != nil {
				return nil, err
			}
		}
		if previous != nil && maps.Equal(previous, observed) {
			return nil, nil
		}
		return json.Marshal(observed)
	})
}

func (s *Service) sendStructureChanges(ctx context.Context, tx *gorm.DB, plan ExecutionPlan, stream, source string, mapping structureMapping, changes []structureChange) error {
	if s.programAuthority == nil {
		return ErrUnavailable
	}
	messages := repo.NewNotifyMessageRepo(tx)
	recipients, err := notify.ResolveRecipients(ctx, messages, mapping.UserIDs, mapping.GroupIDs, 0, func(id int64) (bool, error) {
		subject, err := s.programAuthority(ctx, repo.ProgramAuthorityRef{Kind: "user", ID: id})
		if errors.Is(err, ErrForbidden) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if subject.UserID != id || !permission.AllowsResource(subject, "uns.stream") || !permission.AllowsResource(subject, "uns.source") || !permission.AllowsResource(subject, "uns.read") {
			return false, nil
		}
		return repo.StreamAccessAllowed(ctx, id, repo.FleetEngineerLocalNode, plan.StreamID)
	})
	if err != nil || len(recipients) == 0 {
		return err
	}
	groups, err := notify.RecipientsByLanguage(ctx, tx, recipients)
	if err != nil {
		return err
	}
	labelsByLang := make(map[string]map[string]string, len(groups))
	for lang := range groups {
		labels, err := i18n.ReadLabels(lang, "SourceStream.notice.", "title", "added", "deleted", "renamed", "typeChanged", "declarationChanged", "more")
		if err != nil {
			return err
		}
		labelsByLang[lang] = labels
	}
	// One actionable link per affected mapping; repeated tag changes within it
	// share a single inbox item.
	for len(changes) > 0 {
		target := changes[0].target
		end := 1
		for end < len(changes) && changes[end].target == target {
			end++
		}
		name := target
		meta, err := repo.NewUnsMetaRepo(ctx).Get(ctx, target, false, "collection")
		if err != nil && !errors.Is(err, repo.ErrNotFound) {
			return err
		}
		var table struct{ Name string }
		if json.Unmarshal(meta.Data, &table) == nil && table.Name != "" {
			name = table.Name
		}
		query := url.Values{"view": {"stream"}, "tab": {"mapping"}, "streamId": {strconv.FormatInt(plan.StreamID, 10)}, "collectionId": {target}, "version": {strconv.FormatInt(plan.VersionID, 10)}}
		for lang, ids := range groups {
			labels := labelsByLang[lang]
			var lines []string
			for _, change := range changes[:min(end, 20)] {
				lines = append(lines, change.description(labels))
			}
			if end > 20 {
				lines = append(lines, strings.ReplaceAll(labels["more"], "{count}", strconv.Itoa(end-20)))
			}
			msg := &repo.NotifyMessage{
				Type: notify.TypeInbox, GroupCode: notify.DefaultGroupCode,
				Title:   strings.ReplaceAll(labels["title"], "{stream}", stream),
				Content: fmt.Sprintf("%s → %s → %s\n%s", source, stream, name, strings.Join(lines, "\n")),
				Link:    "/connect?" + query.Encode(), Source: notify.MessageSourceSystem,
				Mode: notify.ModeLive, SenderType: notify.SenderTypeOther,
			}
			if err := messages.InsertTxWithUserMessages(tx, msg, ids); err != nil {
				return err
			}
		}
		changes = changes[end:]
	}
	return nil
}
