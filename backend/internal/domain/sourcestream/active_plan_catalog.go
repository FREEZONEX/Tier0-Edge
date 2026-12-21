package sourcestream

import (
	"context"
	"slices"
	"sync"

	"backend/internal/repo"
)

type ActivePlanCatalog struct {
	service *Service
	mu      sync.Mutex
	token   string
	plans   []ExecutionPlan
}

func (s *Service) NewActivePlanCatalog() *ActivePlanCatalog {
	return &ActivePlanCatalog{service: s}
}

func (c *ActivePlanCatalog) Plans(ctx context.Context) ([]ExecutionPlan, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := repo.NewSourceStreamRepo(ctx)
	if c.token != "" {
		token, err := r.SourcePlanCatalogToken(ctx)
		if err != nil {
			return nil, err
		}
		if token == c.token {
			return slices.Clone(c.plans), nil
		}
	}
	var plans []ExecutionPlan
	token, err := r.ReadSourcePlanSnapshot(ctx, func(snapshot context.Context) error {
		var err error
		plans, err = c.service.Plans(snapshot)
		return err
	})
	if err != nil {
		return nil, err
	}
	c.token, c.plans = "", nil
	if len(plans) <= 64 {
		c.token, c.plans = token, slices.Clone(plans)
	}
	return plans, nil
}

func (c *ActivePlanCatalog) WatchPlans(ctx context.Context) ([]ExecutionPlan, error) {
	plans, err := c.Plans(ctx)
	if err != nil {
		return nil, err
	}
	return c.service.watchPlansWithActive(ctx, plans)
}
