// Package lineage exports the lineage of deployed UNS definitions to an
// external catalog as OpenLineage events.
//
// The feature is off until an administrator enables it. It only reads UNS
// definitions, keeps its settings and delivery state in sys_setting, and
// delivers through its own outbox consumer, so other features never wait on
// a lineage target.
package lineage

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"backend/internal/openlineage"
	"backend/internal/repo"

	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
)

// Planner returns the jobs whose lineage is currently deployed.
type Planner interface {
	Plan(ctx context.Context, settings Settings) ([]openlineage.JobSpec, error)
}

type Service struct {
	destination   Destination
	planner       Planner
	engineName    string
	engineVersion string
	tokenSecret   []byte
	now           func() time.Time
	// pollEvery bounds how late a pass may start after it becomes due.
	pollEvery time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type Option func(*Service)

func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithTokenSecret sets the deployment secret the catalog token key is derived from.
func WithTokenSecret(secret []byte) Option {
	return func(s *Service) { s.tokenSecret = append([]byte(nil), secret...) }
}

func New(destination Destination, planner Planner, engineName, engineVersion string, options ...Option) *Service {
	service := &Service{destination: destination, planner: planner, engineName: engineName, engineVersion: engineVersion,
		now: time.Now, pollEvery: 30 * time.Second}
	for _, option := range options {
		option(service)
	}
	return service
}

func (s *Service) plan(ctx context.Context, settings Settings) ([]openlineage.JobSpec, error) {
	if s.planner == nil {
		return nil, errors.New("lineage planner is unavailable")
	}
	jobs, err := s.planner.Plan(ctx, settings)
	if err != nil {
		return nil, err
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Name < jobs[j].Name })
	return jobs, nil
}

// Start runs synchronization passes in the background while export is on.
func (s *Service) Start(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	go s.loop(runCtx)
}

func (s *Service) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

func (s *Service) loop(ctx context.Context) {
	defer s.wg.Done()
	timer := time.NewTimer(s.pollEvery)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if due, err := s.due(ctx); err != nil {
			logx.WithContext(ctx).Errorf("openlineage: read settings: %v", err)
		} else if due {
			if _, err := s.Reconcile(ctx, false); err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
				logx.WithContext(ctx).Errorf("openlineage: synchronization failed: %v", err)
			}
		}
		timer.Reset(s.pollEvery)
	}
}

func (s *Service) due(ctx context.Context) (bool, error) {
	settings, err := loadSettings(ctx, ctx)
	if err != nil || !settings.Enabled {
		return false, err
	}
	value, err := loadState(ctx, ctx)
	if err != nil {
		return false, err
	}
	return value.Scope != settings.Scope() || s.now().Sub(time.UnixMilli(value.LastRunAt)) >= settings.interval(), nil
}

// UpdateInput is a settings change from the administration page.
type UpdateInput struct {
	Settings Settings
	// Token replaces the stored bearer token; empty keeps it for the same address.
	Token  string
	UserID int64
}

// Update saves settings. A stored token is only kept while the catalog
// address keeps its scheme, host and port, so changing the address needs the
// token again. Turning export off forgets what was declared, so turning it on
// again resends everything.
func (s *Service) Update(ctx context.Context, input UpdateInput) (View, error) {
	next, err := input.Settings.normalize()
	if err != nil {
		return View{}, err
	}
	token, err := normalizeToken(input.Token)
	if err != nil {
		return View{}, err
	}
	sealed := ""
	if token != "" && next.AuthType == AuthBearer {
		if sealed, err = s.sealToken(token); err != nil {
			return View{}, err
		}
	}
	err = repo.GetCommonConn(ctx).WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := loadStored(ctx, tx)
		if err != nil {
			return err
		}
		if input.Settings.Revision != current.Revision {
			return ErrRevision
		}
		stored := storedSettings{Settings: next}
		switch {
		case next.AuthType == AuthNone:
		case sealed != "":
			stored.TokenSealed = sealed
		case current.TokenSealed != "" && endpointOrigin(current.Endpoint) == endpointOrigin(next.Endpoint):
			stored.TokenSealed = current.TokenSealed
		}
		if next.Enabled && next.AuthType == AuthBearer && stored.TokenSealed == "" {
			return &FieldError{Field: "token", Reason: "required"}
		}
		stored.Revision = current.Revision + 1
		stored.UpdatedAt = s.now().UnixMilli()
		stored.UpdatedBy = input.UserID
		if err := saveStored(ctx, tx, stored); err != nil {
			return err
		}
		if !next.Enabled {
			previous, err := loadState(ctx, tx)
			if err != nil {
				return err
			}
			// Keep the epoch so later event IDs never repeat earlier ones.
			return saveState(ctx, tx, state{Epoch: previous.Epoch, Jobs: map[string]jobState{}})
		}
		return nil
	})
	if err != nil {
		return View{}, err
	}
	return s.View(ctx)
}

// Sync runs a synchronization pass now.
func (s *Service) Sync(ctx context.Context, full bool) (View, error) {
	settings, err := loadSettings(ctx, ctx)
	if err != nil {
		return View{}, err
	}
	if !settings.Enabled {
		return View{}, &FieldError{Field: "enabled", Reason: "disabled"}
	}
	if _, err := s.Reconcile(ctx, full); err != nil && !errors.Is(err, ErrBusy) {
		return View{}, err
	}
	return s.View(ctx)
}
