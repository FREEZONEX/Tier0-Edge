package unsv2

import (
	"context"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"gorm.io/gorm"
)

func (s *Service) tryRecordCreateBatch(ctx context.Context, tx *gorm.DB, p *plan) (map[int]Result, error) {
	if len(p.Items) < 2 || p.Items[0].Action != "record.create" {
		return nil, nil
	}
	first := p.Items[0]
	if first.CollectionID.Ref != "" || !unsmeta.ValidID(first.CollectionID.ID) {
		return nil, nil
	}
	prior := priorRecordWriteTargets(ctx)
	seen := make(map[string]bool, len(p.Items))
	ids := make([]string, 0, len(p.Items))
	values := make([]map[string]any, 0, len(p.Items))
	for _, index := range p.Order {
		item := p.Items[index]
		if item.Action != "record.create" || item.CollectionID != first.CollectionID || item.ID.Ref != "" || !unsmeta.ValidID(item.ID.ID) ||
			item.ExpectedRevision != 0 || item.ManagedBy != nil || item.ReturnDocument != "" || item.LockToken != "" || len(item.LockTokens) != 0 || item.Release ||
			len(item.Bindings) != 0 || len(item.DependsOn) != 0 || len(item.Filter) != 0 || item.Upsert || len(item.Update) != 0 ||
			len(item.Conditions) != 0 || len(item.Operations) != 0 || len(item.ArrayFilters) != 0 || item.Kind != "" || item.Query != nil ||
			seen[item.ID.ID] || prior[repo.UnsRecordLock{CollectionID: item.CollectionID.ID, RecordID: item.ID.ID}] {
			return nil, nil
		}
		var value map[string]any
		if decodeChangeData(item.Data, &value) != nil || value == nil {
			return nil, nil
		}
		seen[item.ID.ID] = true
		ids = append(ids, item.ID.ID)
		values = append(values, value)
	}
	authorize := batchMutationAuthorizer(ctx, len(ids))
	if err := authorize(first); err != nil {
		return nil, itemFault(0, first, err)
	}
	created, err := s.metadata.TryCreatePrelockedLocalRecords(ctx, tx, first.CollectionID.ID, ids, values)
	if created == nil || err != nil {
		return nil, err
	}
	results := make(map[int]Result, len(created))
	for i, index := range p.Order {
		item := p.Items[index]
		results[index] = Result{OpID: item.OpID, Action: item.Action, ID: created[i].ID, CollectionID: created[i].CollectionID,
			Status: "created", Revision: created[i].Revision, Delivery: &WriteDelivery{State: "localCompleted", LocalCommitted: true}}
	}
	return results, nil
}
