package lineage

import (
	"context"
	"sort"

	"backend/internal/repo"
)

const maxListedFailures = 20

// View is the settings page content: settings and progress. It never carries
// the token.
type View struct {
	Settings Settings `json:"settings"`
	// TokenUnreadable means the stored token must be entered again.
	TokenUnreadable         bool              `json:"tokenUnreadable,omitempty"`
	DefaultDatasetNamespace string            `json:"defaultDatasetNamespace"`
	DefaultPaths            map[string]string `json:"defaultPaths"`
	Status                  Status            `json:"status"`
}

type Status struct {
	LastRunAt   int64     `json:"lastRunAt"`
	LastError   string    `json:"lastError,omitempty"`
	LastSummary Summary   `json:"lastSummary"`
	Jobs        int       `json:"jobs"`
	Delivered   int       `json:"delivered"`
	Pending     int       `json:"pending"`
	Retrying    int       `json:"retrying"`
	Failed      int       `json:"failed"`
	Failures    []Failure `json:"failures"`
}

type Failure struct {
	Job       string `json:"job"`
	Attempts  int    `json:"attempts"`
	Error     string `json:"error"`
	UpdatedAt int64  `json:"updatedAt"`
	Abandoned bool   `json:"abandoned"`
}

// NamespaceDefaulter supplies the dataset namespace used when none is set.
type NamespaceDefaulter interface {
	DefaultNamespace(ctx context.Context) string
}

func (s *Service) View(ctx context.Context) (View, error) {
	stored, err := loadStored(ctx, ctx)
	if err != nil {
		return View{}, err
	}
	view := View{Settings: stored.Settings, DefaultPaths: map[string]string{}, Status: Status{Failures: []Failure{}}}
	for profile, path := range DefaultPaths {
		view.DefaultPaths[string(profile)] = path
	}
	if defaulter, ok := s.planner.(NamespaceDefaulter); ok {
		view.DefaultDatasetNamespace = defaulter.DefaultNamespace(ctx)
	}
	if stored.TokenSealed != "" {
		if _, err := s.openToken(stored.TokenSealed); err != nil {
			view.TokenUnreadable = true
		}
	}
	value, err := loadState(ctx, ctx)
	if err != nil {
		return View{}, err
	}
	view.Status.LastRunAt, view.Status.LastError, view.Status.LastSummary = value.LastRunAt, value.LastError, value.LastSummary
	ids := make([]string, 0, len(value.Jobs))
	jobByEvent := make(map[string]string, len(value.Jobs))
	for name, job := range value.Jobs {
		if !job.Removed {
			view.Status.Jobs++
		}
		ids = append(ids, job.EventID)
		jobByEvent[job.EventID] = name
	}
	statuses, err := repo.NewOutboxRepo(ctx).EventStatuses(ctx, ids)
	if err != nil {
		return View{}, err
	}
	for id, status := range statuses {
		switch {
		case status.Status == "done":
			view.Status.Delivered++
		case status.Status == "dead":
			view.Status.Failed++
		case status.Attempts > 0:
			view.Status.Retrying++
		default:
			view.Status.Pending++
		}
		if status.Status == "dead" || status.Attempts > 0 && status.Status != "done" {
			view.Status.Failures = append(view.Status.Failures, Failure{Job: jobByEvent[id], Attempts: status.Attempts,
				Error: truncate(status.LastError, 500), UpdatedAt: status.UpdatedTime.UnixMilli(), Abandoned: status.Status == "dead"})
		}
	}
	sort.Slice(view.Status.Failures, func(i, j int) bool {
		return view.Status.Failures[i].UpdatedAt > view.Status.Failures[j].UpdatedAt
	})
	if len(view.Status.Failures) > maxListedFailures {
		view.Status.Failures = view.Status.Failures[:maxListedFailures]
	}
	return view, nil
}
