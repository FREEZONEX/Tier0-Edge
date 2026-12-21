package lineage

import (
	"context"
	"encoding/json"
	"errors"

	"backend/internal/repo"
)

// state records what has been declared to the current target. It is written
// in the same transaction as the outbox events that deliver the declarations.
type state struct {
	Scope string `json:"scope,omitempty"`
	// Epoch changes whenever the state starts over, so event IDs planned after
	// a reset never collide with rows already in the outbox.
	Epoch       string              `json:"epoch,omitempty"`
	Jobs        map[string]jobState `json:"jobs,omitempty"`
	LastRunAt   int64               `json:"lastRunAt,omitempty"`
	LastError   string              `json:"lastError,omitempty"`
	LastSummary Summary             `json:"lastSummary"`
}

type jobState struct {
	Fingerprint string `json:"fingerprint"`
	EventID     string `json:"eventId"`
	JobType     string `json:"jobType"`
	Processing  string `json:"processing"`
	Generation  int    `json:"generation,omitempty"`
	Removed     bool   `json:"removed,omitempty"`
}

// Summary describes one synchronization pass.
type Summary struct {
	Jobs     int  `json:"jobs"`
	Enqueued int  `json:"enqueued"`
	Removed  int  `json:"removed"`
	Retried  int  `json:"retried"`
	Full     bool `json:"full"`
}

func loadState(ctx context.Context, db any) (state, error) {
	raw, err := repo.NewSystemSettingRepo(db).GetSetting(ctx, stateKey)
	if errors.Is(err, repo.ErrNotFound) {
		return state{Jobs: map[string]jobState{}}, nil
	}
	if err != nil {
		return state{}, err
	}
	var value state
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return state{}, err
	}
	if value.Jobs == nil {
		value.Jobs = map[string]jobState{}
	}
	return value, nil
}

func saveState(ctx context.Context, db any, value state) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return repo.NewSystemSettingRepo(db).PutSetting(ctx, stateKey, string(raw))
}
