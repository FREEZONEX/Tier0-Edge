package sourcestream

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"backend/internal/domain/mqtt"
	"backend/internal/repo"
	"gorm.io/gorm"
)

func (s *Service) MQTTTopicScopes(ctx context.Context, ids []int64) ([]mqtt.TopicScope, error) {
	scopes := []mqtt.TopicScope{}
	seen := map[int64]bool{}
	for _, id := range ids {
		if id <= 0 {
			return nil, repo.ErrInvalidArgument
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, repo.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var def SourceDefinition
		if row.DesiredState == "disabled" || json.Unmarshal([]byte(row.Document), &def) != nil || def.Protocol != MQTT || def.ConnectionRole() != ServerRole || def.CredentialRef == "" || def.Validate() != nil {
			continue
		}
		prefix := MQTTServerPrefix(id, def.CredentialRef)
		filters := make([]string, 0, len(def.MQTT.TopicFilters))
		for _, filter := range def.MQTT.TopicFilters {
			filters = append(filters, prefix+filter)
		}
		if len(filters) > 0 {
			scopes = append(scopes, mqtt.TopicScope{SourceID: strconv.FormatInt(id, 10), Prefix: prefix, Filters: filters, Revision: row.ConfigRevision})
		}
	}
	return scopes, nil
}

func (s *Service) MQTTTopicScopeCurrent(ctx context.Context, scope mqtt.TopicScope) (bool, error) {
	id, err := strconv.ParseInt(scope.SourceID, 10, 64)
	if err != nil {
		return false, nil
	}
	scopes, err := s.MQTTTopicScopes(ctx, []int64{id})
	return len(scopes) == 1 && scopes[0].Revision == scope.Revision && scopes[0].Prefix == scope.Prefix, err
}
