package samplestream

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"sync"
	"time"
)

var ErrNotFound = errors.New("sample subscription not found")
var ErrConflict = errors.New("sample subscription conflict")
var ErrCapacity = errors.New("sample subscription capacity exceeded")

type Definition struct {
	ID           string    `json:"subscriptionId"`
	CollectionID string    `json:"collectionId,omitempty"`
	RecordIDs    []string  `json:"recordIds"`
	Version      uint64    `json:"version"`
	ExpiresAt    time.Time `json:"expiresAt"`
}

type dynamicSession struct {
	changed chan struct{}
}

type registryEntry struct {
	gate       sync.RWMutex
	owner      string
	definition Definition
	active     chan struct{}
	dynamic    *dynamicSession
}

type Registry struct {
	mu         sync.Mutex
	entries    map[string]*registryEntry
	maxEntries int
	maxPoints  int
	ttl        time.Duration
}

func NewRegistry(maxEntries, maxPoints int, ttl time.Duration) (*Registry, error) {
	if maxEntries < 1 || maxPoints < 1 || ttl <= 0 {
		return nil, ErrInvalid
	}
	return &Registry{entries: make(map[string]*registryEntry), maxEntries: maxEntries, maxPoints: maxPoints, ttl: ttl}, nil
}

func cloneDefinition(value Definition) Definition {
	value.RecordIDs = append([]string{}, value.RecordIDs...)
	return value
}

func (r *Registry) expire(now time.Time) {
	for id, entry := range r.entries {
		if entry.active == nil && entry.dynamic == nil && !now.Before(entry.definition.ExpiresAt) {
			delete(r.entries, id)
		}
	}
}

func (r *Registry) get(owner, id string, now time.Time) (*registryEntry, error) {
	r.expire(now)
	entry, ok := r.entries[id]
	if owner == "" || !ok || entry.owner != owner {
		return nil, ErrNotFound
	}
	entry.definition.ExpiresAt = now.Add(r.ttl)
	return entry, nil
}

func (r *Registry) lockEntry(owner, id string) (*registryEntry, func(), error) {
	r.mu.Lock()
	entry, err := r.get(owner, id, time.Now())
	r.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	entry.gate.Lock()
	r.mu.Lock()
	current, err := r.get(owner, id, time.Now())
	if err != nil || current != entry {
		r.mu.Unlock()
		entry.gate.Unlock()
		return nil, nil, ErrNotFound
	}
	return entry, func() {
		r.mu.Unlock()
		entry.gate.Unlock()
	}, nil
}

func (r *Registry) Create(owner string) (Definition, error) {
	if owner == "" || len(owner) > 512 {
		return Definition{}, ErrInvalid
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return Definition{}, err
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expire(now)
	if len(r.entries) >= r.maxEntries {
		return Definition{}, ErrCapacity
	}
	id := "sub_" + hex.EncodeToString(random[:])
	if _, exists := r.entries[id]; exists {
		return Definition{}, ErrConflict
	}
	definition := Definition{ID: id, RecordIDs: []string{}, Version: 1, ExpiresAt: now.Add(r.ttl)}
	r.entries[id] = &registryEntry{owner: owner, definition: definition}
	return cloneDefinition(definition), nil
}

func (r *Registry) Get(owner, id string) (Definition, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, err := r.get(owner, id, time.Now())
	if err != nil {
		return Definition{}, err
	}
	return cloneDefinition(entry.definition), nil
}

func (r *Registry) Modify(owner, id, collection string, records []string, expected uint64, add bool) (Definition, error) {
	if !validPoint(Point{CollectionID: collection, RecordID: "_"}) || len(records) == 0 || len(records) > r.maxPoints {
		return Definition{}, ErrInvalid
	}
	unique := make(map[string]struct{}, len(records))
	for _, id := range records {
		if !validPoint(Point{CollectionID: collection, RecordID: id}) {
			return Definition{}, ErrInvalid
		}
		if _, exists := unique[id]; exists {
			return Definition{}, ErrInvalid
		}
		unique[id] = struct{}{}
	}
	entry, unlock, err := r.lockEntry(owner, id)
	if err != nil {
		return Definition{}, err
	}
	defer unlock()
	if entry.definition.Version != expected || entry.definition.CollectionID != "" && entry.definition.CollectionID != collection {
		return Definition{}, ErrConflict
	}
	updated := make(map[string]struct{}, len(entry.definition.RecordIDs)+len(records))
	for _, record := range entry.definition.RecordIDs {
		updated[record] = struct{}{}
	}
	for record := range unique {
		if add {
			updated[record] = struct{}{}
		} else {
			if _, exists := updated[record]; !exists {
				return Definition{}, ErrNotFound
			}
			delete(updated, record)
		}
	}
	if len(updated) > r.maxPoints {
		return Definition{}, ErrCapacity
	}
	entry.definition.CollectionID = collection
	entry.definition.RecordIDs = make([]string, 0, len(updated))
	for record := range updated {
		entry.definition.RecordIDs = append(entry.definition.RecordIDs, record)
	}
	sort.Strings(entry.definition.RecordIDs)
	entry.definition.Version++
	if entry.active != nil {
		close(entry.active)
		entry.active = nil
	}
	if entry.dynamic != nil {
		close(entry.dynamic.changed)
		entry.dynamic.changed = make(chan struct{})
	}
	return cloneDefinition(entry.definition), nil
}

func (r *Registry) Open(owner, id string) (Definition, <-chan struct{}, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, err := r.get(owner, id, time.Now())
	if err != nil {
		return Definition{}, nil, nil, err
	}
	if entry.active != nil || entry.dynamic != nil {
		return Definition{}, nil, nil, ErrConflict
	}
	if len(entry.definition.RecordIDs) == 0 {
		return Definition{}, nil, nil, ErrInvalid
	}
	active := make(chan struct{})
	entry.active = active
	var once sync.Once
	release := func() {
		once.Do(func() {
			entry.gate.Lock()
			defer entry.gate.Unlock()
			r.mu.Lock()
			defer r.mu.Unlock()
			if entry.active == active {
				close(active)
				entry.active = nil
				entry.definition.ExpiresAt = time.Now().Add(r.ttl)
			}
		})
	}
	return cloneDefinition(entry.definition), active, release, nil
}

func (r *Registry) openDynamic(owner, id string) (Definition, *dynamicSession, <-chan struct{}, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, err := r.get(owner, id, time.Now())
	if err != nil {
		return Definition{}, nil, nil, nil, err
	}
	if entry.active != nil || entry.dynamic != nil {
		return Definition{}, nil, nil, nil, ErrConflict
	}
	if len(entry.definition.RecordIDs) == 0 {
		return Definition{}, nil, nil, nil, ErrInvalid
	}
	session := &dynamicSession{changed: make(chan struct{})}
	entry.dynamic = session
	var once sync.Once
	release := func() {
		once.Do(func() {
			entry.gate.Lock()
			defer entry.gate.Unlock()
			r.mu.Lock()
			defer r.mu.Unlock()
			if entry.dynamic == session {
				close(session.changed)
				entry.dynamic = nil
				entry.definition.ExpiresAt = time.Now().Add(r.ttl)
			}
		})
	}
	return cloneDefinition(entry.definition), session, session.changed, release, nil
}

func (r *Registry) refreshDynamic(owner, id string, session *dynamicSession) (Definition, <-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, err := r.get(owner, id, time.Now())
	if err != nil || session == nil || entry.dynamic != session {
		return Definition{}, nil, ErrNotFound
	}
	return cloneDefinition(entry.definition), session.changed, nil
}

func (r *Registry) writeDynamic(owner, id string, version uint64, session *dynamicSession, write func() error) error {
	if write == nil || session == nil {
		return ErrInvalid
	}
	r.mu.Lock()
	entry, err := r.get(owner, id, time.Now())
	r.mu.Unlock()
	if err != nil {
		return err
	}
	entry.gate.RLock()
	defer entry.gate.RUnlock()
	r.mu.Lock()
	current, err := r.get(owner, id, time.Now())
	if err != nil || current != entry || entry.dynamic != session || entry.definition.Version != version {
		r.mu.Unlock()
		return ErrConflict
	}
	r.mu.Unlock()
	return write()
}

// WriteFrame fences a bounded network write against subscription changes. The callback must not re-enter the registry.
func (r *Registry) WriteFrame(owner, id string, version uint64, active <-chan struct{}, point *Point, write func() error) error {
	if write == nil || active == nil {
		return ErrInvalid
	}
	r.mu.Lock()
	entry, err := r.get(owner, id, time.Now())
	r.mu.Unlock()
	if err != nil {
		return err
	}
	entry.gate.RLock()
	defer entry.gate.RUnlock()
	r.mu.Lock()
	current, err := r.get(owner, id, time.Now())
	if err != nil || current != entry || entry.active != active || entry.definition.Version != version {
		r.mu.Unlock()
		return ErrConflict
	}
	if point != nil {
		index := sort.SearchStrings(entry.definition.RecordIDs, point.RecordID)
		if point.CollectionID != entry.definition.CollectionID || index == len(entry.definition.RecordIDs) || entry.definition.RecordIDs[index] != point.RecordID {
			r.mu.Unlock()
			return ErrNotFound
		}
	}
	r.mu.Unlock()
	return write()
}

func (r *Registry) Delete(owner, id string) error {
	entry, unlock, err := r.lockEntry(owner, id)
	if err != nil {
		return err
	}
	defer unlock()
	delete(r.entries, id)
	if entry.active != nil {
		close(entry.active)
		entry.active = nil
	}
	if entry.dynamic != nil {
		close(entry.dynamic.changed)
		entry.dynamic = nil
	}
	return nil
}
