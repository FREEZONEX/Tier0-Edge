package sourcestream

import (
	"context"
	"sync"

	"backend/internal/repo"
)

// SourceInputMatcher belongs to one protocol watch. Execution and commit
// retain their independent live authorization and configuration gates.
type SourceInputMatcher struct {
	service            *Service
	mu                 sync.Mutex
	token              string
	plans              []ExecutionPlan
	sourceID, revision int64
}

func (s *Service) NewSourceInputMatcher() *SourceInputMatcher {
	return &SourceInputMatcher{service: s}
}

// DurablePointPlans reuses the active watch only for a single fixed UA
// subscriber. A watch opened for a candidate may have since matched an
// activated plan. Rollouts still need the live evidence generation.
func (m *SourceInputMatcher) DurablePointPlans(group []ExecutionPlan) []ExecutionPlan {
	if len(group) != 1 || group[0].RolloutBindingIdentity != "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.plans) == 1 && m.plans[0].ExecutionRef == group[0].ExecutionRef {
		group = m.plans
	}
	p := &group[0]
	if p.Candidate || p.pointMQTT == nil || m.service.pointSubscription(p.ExecutionRef) != p.pointMQTT || !p.pointMQTT.sole.Load() {
		return nil
	}
	return group
}

// Plans returns the read-only active plans for this watch's next input or window.
func (m *SourceInputMatcher) Plans(ctx context.Context, sourceID, revision int64) ([]ExecutionPlan, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := repo.NewSourceStreamRepo(ctx)
	if m.token != "" && m.sourceID == sourceID && m.revision == revision {
		token, err := r.SourcePlanCatalogToken(ctx)
		if err != nil {
			return nil, err
		}
		if token == m.token {
			return m.plans, nil
		}
	}
	var plans []ExecutionPlan
	token, err := r.ReadSourcePlanSnapshot(ctx, func(snapshot context.Context) error {
		current, err := m.service.Plans(snapshot)
		if err != nil {
			return err
		}
		for _, plan := range current {
			if plan.SourceID == sourceID && plan.SourceRevision == revision {
				plans = append(plans, plan)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Retain only this watch's plans, with a bounded cache.
	m.token, m.plans = "", nil
	if len(plans) <= 64 {
		m.token, m.plans = token, plans
		m.sourceID, m.revision = sourceID, revision
	}
	return plans, nil
}

func (m *SourceInputMatcher) Match(ctx context.Context, sourceID, revision int64, resource string) ([]ExecutionRef, error) {
	plans, err := m.Plans(ctx, sourceID, revision)
	if err != nil {
		return nil, err
	}
	refs := []ExecutionRef{}
	for _, plan := range plans {
		if plan.SourceAcquisitionKey() != "" || plan.Entry == nil && plan.Definition.Program == nil {
			continue
		}
		if plan.MatchesSourceInput(sourceID, resource) {
			refs = append(refs, plan.ExecutionRef)
		}
	}
	return refs, nil
}
