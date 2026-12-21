package collectionalarm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"backend/internal/infra/privatefs"
)

const (
	stateVersion = 1
	stateFile    = "collection-alarms.json"
	maxDataBytes = 128 * 1024 * 1024
	MaxRules     = 16384
	maxPending   = 2 * MaxRules
)

type localState struct {
	Version      int              `json:"version"`
	Target       string           `json:"target,omitempty"`
	Sequence     uint64           `json:"sequence"`
	Rules        map[string]Rule  `json:"rules"`
	Active       map[string]Event `json:"active"`
	LocalPending []Event          `json:"localPending,omitempty"`
	Pending      []Event          `json:"pending"`
	AppliedAt    map[string]int64 `json:"appliedAt"`
}

func readState(directory string) (localState, error) {
	state := localState{
		Version: stateVersion, Rules: make(map[string]Rule), Active: make(map[string]Event),
		AppliedAt: make(map[string]int64),
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return state, err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return state, err
	}
	if !info.IsDir() || !privatefs.IsPrivate(directory, info) {
		return state, errors.New("collectionalarm: state directory must be private")
	}
	path := filepath.Join(directory, stateFile)
	info, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() || !privatefs.IsPrivate(path, info) || info.Size() > maxDataBytes {
		return state, errors.New("collectionalarm: invalid state file")
	}
	file, err := os.Open(path)
	if err != nil {
		return state, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxDataBytes+1))
	if err != nil {
		return state, err
	}
	if len(raw) > maxDataBytes {
		return state, ErrCapacity
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return state, fmt.Errorf("collectionalarm: decode state: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF || state.Version != stateVersion ||
		!validText(state.Target, maxIdentifierLen, true) || state.Rules == nil ||
		state.AppliedAt == nil || state.Active == nil || len(state.Rules) > MaxRules ||
		len(state.Active) > 2*MaxRules || len(state.Pending) > maxPending || len(state.LocalPending) > maxPending {
		return state, errors.New("collectionalarm: unsupported or invalid state")
	}
	for id, rule := range state.Rules {
		if id == "" || rule.ID != id || rule.Revision <= 0 || rule.Validate() != nil {
			return state, ErrInvalid
		}
	}
	for _, event := range state.Active {
		if event.Validate() != nil || event.State != StateOpen || event.Sequence > state.Sequence {
			return state, ErrInvalid
		}
	}
	var sequence uint64
	for _, event := range state.Pending {
		if event.Validate() != nil || event.Sequence <= sequence || event.Sequence > state.Sequence {
			return state, ErrInvalid
		}
		sequence = event.Sequence
	}
	for _, event := range state.LocalPending {
		if event.Validate() != nil || !event.Rule.IsPoint() || event.Sequence > state.Sequence {
			return state, ErrInvalid
		}
	}
	return state, nil
}

// writeState is called only by control-plane requests and the alarm worker.
func writeState(directory string, state localState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(raw) > maxDataBytes {
		return ErrCapacity
	}
	file, err := os.CreateTemp(directory, ".collection-alarm-")
	if err != nil {
		return err
	}
	name := file.Name()
	defer os.Remove(name)
	_, err = file.Write(raw)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err = os.Rename(name, filepath.Join(directory, stateFile)); err != nil {
		return err
	}
	return privatefs.SyncDir(directory)
}
