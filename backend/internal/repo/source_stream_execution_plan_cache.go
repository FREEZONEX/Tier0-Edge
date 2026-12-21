package repo

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"slices"
	"sync"

	"backend/internal/operationcontract"
	"backend/internal/streamexec"
	"golang.org/x/sync/singleflight"
)

var verifiedProgramParentDocuments = struct {
	sync.Mutex
	entries map[[32]byte]struct{}
	order   [][32]byte
	flight  singleflight.Group
}{entries: make(map[[32]byte]struct{})}

func validateProgramParentDocument(raw json.RawMessage) error {
	validate := func() error {
		var parent streamConfig
		return json.Unmarshal(raw, &parent)
	}
	if len(raw) < 64<<10 || len(raw) > 16<<20 {
		return validate()
	}
	key := sha256.Sum256(raw)
	cache := &verifiedProgramParentDocuments
	cache.Lock()
	_, found := cache.entries[key]
	cache.Unlock()
	if found {
		return nil
	}
	_, err, _ := cache.flight.Do(hex.EncodeToString(key[:]), func() (any, error) {
		cache.Lock()
		_, found := cache.entries[key]
		cache.Unlock()
		if found {
			return nil, nil
		}
		if err := validate(); err != nil {
			return nil, err
		}
		cache.Lock()
		if len(cache.order) >= 128 {
			delete(cache.entries, cache.order[0])
			cache.order = cache.order[1:]
		}
		cache.entries[key] = struct{}{}
		cache.order = append(cache.order, key)
		cache.Unlock()
		return nil, nil
	})
	return err
}

type cachedExecutionPlan struct {
	plan ProgramExecutionPlan
	size int
}

func cloneProgramExecutionPlan(plan ProgramExecutionPlan) ProgramExecutionPlan {
	plan.Authority.Scopes = slices.Clone(plan.Authority.Scopes)
	plan.Sources = slices.Clone(plan.Sources)
	for i := range plan.Sources {
		plan.Sources[i].Resources = slices.Clone(plan.Sources[i].Resources)
	}
	return plan
}

var verifiedExecutionPlans = struct {
	sync.Mutex
	entries map[[32]byte]cachedExecutionPlan
	order   [][32]byte
	bytes   int
	flight  singleflight.Group
}{entries: make(map[[32]byte]cachedExecutionPlan)}

type versionKeyIdentity struct{ stream, version int64 }

type versionKeyEntry struct {
	version StreamVersion
	key     [32]byte
	size    int
}

var recentVersionKeys = struct {
	sync.Mutex
	entries map[versionKeyIdentity]versionKeyEntry
	order   []versionKeyIdentity
	bytes   int
}{entries: make(map[versionKeyIdentity]versionKeyEntry)}

func executionPlanCacheKey(version StreamVersion) [32]byte {
	identity := versionKeyIdentity{stream: version.StreamID, version: version.ID}
	cache := &recentVersionKeys
	cache.Lock()
	entry, found := cache.entries[identity]
	if found && entry.version == version {
		cache.Unlock()
		return entry.key
	}
	cache.Unlock()
	h := sha256.New()
	var buf [8]byte
	number := func(value uint64) {
		binary.LittleEndian.PutUint64(buf[:], value)
		_, _ = h.Write(buf[:])
	}
	text := func(value string) {
		number(uint64(len(value)))
		_, _ = io.WriteString(h, value)
	}
	number(uint64(version.ID))
	number(uint64(version.StreamID))
	number(uint64(version.SourceRevision))
	number(uint64(version.ActivatedAt))
	number(uint64(version.CreatedAt))
	text(version.Document)
	text(version.SourceManifest)
	text(version.ProgramManifest)
	var key [32]byte
	copy(key[:], h.Sum(nil))
	size := len(version.Document) + len(version.SourceManifest) + len(version.ProgramManifest)
	const maxVersionKeyBytes = 16 << 20
	if identity.stream > 0 && identity.version > 0 && size <= maxVersionKeyBytes {
		cache.Lock()
		if previous, ok := cache.entries[identity]; ok {
			cache.bytes -= previous.size
			if i := slices.Index(cache.order, identity); i >= 0 {
				cache.order = slices.Delete(cache.order, i, i+1)
			}
		}
		for len(cache.order) > 0 && (len(cache.order) >= 16 || cache.bytes+size > maxVersionKeyBytes) {
			oldest := cache.order[0]
			cache.order = cache.order[1:]
			cache.bytes -= cache.entries[oldest].size
			delete(cache.entries, oldest)
		}
		cache.entries[identity] = versionKeyEntry{version: version, key: key, size: size}
		cache.order = append(cache.order, identity)
		cache.bytes += size
		cache.Unlock()
	}
	return key
}

func validateProgramExecutionPlanCached(version StreamVersion, fields map[string]json.RawMessage) (ProgramExecutionPlan, error) {
	if len(version.ProgramManifest) < 64<<10 {
		return validateProgramExecutionPlan(version, fields)
	}
	key := executionPlanCacheKey(version)
	cache := &verifiedExecutionPlans
	cache.Lock()
	entry, found := cache.entries[key]
	cache.Unlock()
	if !found {
		value, err, _ := cache.flight.Do(hex.EncodeToString(key[:]), func() (any, error) {
			cache.Lock()
			existing, found := cache.entries[key]
			cache.Unlock()
			if found {
				return existing, nil
			}
			plan, err := validateProgramExecutionPlan(version, fields)
			if err != nil {
				return nil, err
			}
			entry := cachedExecutionPlan{plan: plan, size: len(fields[programExecutionPlanField]) * 4}
			const maxCacheBytes = 16 << 20
			if entry.size <= maxCacheBytes {
				cache.Lock()
				for len(cache.order) > 0 && (len(cache.order) >= 32 || cache.bytes+entry.size > maxCacheBytes) {
					oldest := cache.order[0]
					cache.order = cache.order[1:]
					cache.bytes -= cache.entries[oldest].size
					delete(cache.entries, oldest)
				}
				cache.entries[key] = entry
				cache.order = append(cache.order, key)
				cache.bytes += entry.size
				cache.Unlock()
			}
			return entry, nil
		})
		if err != nil {
			return ProgramExecutionPlan{}, err
		}
		entry = value.(cachedExecutionPlan)
	}
	return cloneProgramExecutionPlan(entry.plan), nil
}

type cachedSourceSnapshots struct {
	snapshots []StreamSourceSnapshot
	size      int
}

var verifiedSourceSnapshots = struct {
	sync.Mutex
	entries map[[32]byte]cachedSourceSnapshots
	order   [][32]byte
	bytes   int
	flight  singleflight.Group
}{entries: make(map[[32]byte]cachedSourceSnapshots)}

func cachedProgramSourceSnapshots(version StreamVersion) ([]StreamSourceSnapshot, error) {
	key := executionPlanCacheKey(version)
	cache := &verifiedSourceSnapshots
	cache.Lock()
	entry, found := cache.entries[key]
	cache.Unlock()
	if !found {
		value, err, _ := cache.flight.Do(hex.EncodeToString(key[:]), func() (any, error) {
			cache.Lock()
			existing, found := cache.entries[key]
			cache.Unlock()
			if found {
				return existing, nil
			}
			snapshots, err := version.programSourcesUncached()
			if err != nil {
				return nil, err
			}
			entry := cachedSourceSnapshots{snapshots: snapshots, size: len(version.SourceManifest) * 4}
			const maxCacheBytes = 16 << 20
			if entry.size <= maxCacheBytes {
				cache.Lock()
				for len(cache.order) > 0 && (len(cache.order) >= 32 || cache.bytes+entry.size > maxCacheBytes) {
					oldest := cache.order[0]
					cache.order = cache.order[1:]
					cache.bytes -= cache.entries[oldest].size
					delete(cache.entries, oldest)
				}
				cache.entries[key] = entry
				cache.order = append(cache.order, key)
				cache.bytes += entry.size
				cache.Unlock()
			}
			return entry, nil
		})
		if err != nil {
			return nil, err
		}
		entry = value.(cachedSourceSnapshots)
	}
	copy := slices.Clone(entry.snapshots)
	for i := range copy {
		copy[i].ReadResources = slices.Clone(copy[i].ReadResources)
		copy[i].Resources = slices.Clone(copy[i].Resources)
		copy[i].DeclaredResources = slices.Clone(copy[i].DeclaredResources)
	}
	return copy, nil
}

type cachedManifest struct {
	manifest streamexec.ProgramManifest
	size     int
}

func cloneProgramManifest(manifest streamexec.ProgramManifest) streamexec.ProgramManifest {
	manifest.Sources = slices.Clone(manifest.Sources)
	for i := range manifest.Sources {
		manifest.Sources[i].Resources = slices.Clone(manifest.Sources[i].Resources)
	}
	manifest.Topics = slices.Clone(manifest.Topics)
	manifest.Entries = slices.Clone(manifest.Entries)
	cloneOperation := func(original *operationcontract.Resource) *operationcontract.Resource {
		if original == nil {
			return nil
		}
		copy := *original
		copy.InputSchema = slices.Clone(original.InputSchema)
		copy.OutputSchema = slices.Clone(original.OutputSchema)
		return &copy
	}
	for i := range manifest.Entries {
		entry := &manifest.Entries[i]
		entry.ResourceRefs = slices.Clone(entry.ResourceRefs)
		entry.TopicIDs = slices.Clone(entry.TopicIDs)
		entry.Control = cloneOperation(entry.Control)
		entry.Request = cloneOperation(entry.Request)
	}
	return manifest
}

var verifiedProgramManifests = struct {
	sync.Mutex
	entries map[[32]byte]cachedManifest
	order   [][32]byte
	bytes   int
	flight  singleflight.Group
}{entries: make(map[[32]byte]cachedManifest)}

func cachedProgramV2Manifest(version StreamVersion) (streamexec.ProgramManifest, error) {
	key := executionPlanCacheKey(version)
	cache := &verifiedProgramManifests
	cache.Lock()
	entry, found := cache.entries[key]
	cache.Unlock()
	if !found {
		value, err, _ := cache.flight.Do(hex.EncodeToString(key[:]), func() (any, error) {
			cache.Lock()
			existing, found := cache.entries[key]
			cache.Unlock()
			if found {
				return existing, nil
			}
			manifest, err := version.programV2ManifestUncached()
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(manifest)
			if err != nil {
				return nil, ErrInvalidArgument
			}
			entry := cachedManifest{manifest: manifest, size: len(encoded) * 4}
			const maxCacheBytes = 16 << 20
			if entry.size <= maxCacheBytes {
				cache.Lock()
				for len(cache.order) > 0 && (len(cache.order) >= 32 || cache.bytes+entry.size > maxCacheBytes) {
					oldest := cache.order[0]
					cache.order = cache.order[1:]
					cache.bytes -= cache.entries[oldest].size
					delete(cache.entries, oldest)
				}
				cache.entries[key] = entry
				cache.order = append(cache.order, key)
				cache.bytes += entry.size
				cache.Unlock()
			}
			return entry, nil
		})
		if err != nil {
			return streamexec.ProgramManifest{}, err
		}
		entry = value.(cachedManifest)
	}
	return cloneProgramManifest(entry.manifest), nil
}

type cachedBindings struct {
	bindings []ProgramUNSBinding
	size     int
}

func cloneProgramBindings(bindings []ProgramUNSBinding) []ProgramUNSBinding {
	copy := slices.Clone(bindings)
	for i := range copy {
		if copy[i].CloudTarget != nil {
			target := *copy[i].CloudTarget
			copy[i].CloudTarget = &target
		}
	}
	return copy
}

var verifiedProgramBindings = struct {
	sync.Mutex
	entries map[[32]byte]cachedBindings
	order   [][32]byte
	bytes   int
	flight  singleflight.Group
}{entries: make(map[[32]byte]cachedBindings)}

func cachedProgramV2Bindings(version StreamVersion) ([]ProgramUNSBinding, error) {
	key := executionPlanCacheKey(version)
	cache := &verifiedProgramBindings
	cache.Lock()
	entry, found := cache.entries[key]
	cache.Unlock()
	if !found {
		value, err, _ := cache.flight.Do(hex.EncodeToString(key[:]), func() (any, error) {
			cache.Lock()
			existing, found := cache.entries[key]
			cache.Unlock()
			if found {
				return existing, nil
			}
			bindings, err := version.programV2BindingsUncached()
			if err != nil {
				return nil, err
			}
			entry := cachedBindings{bindings: bindings, size: len(bindings)*1024 + 1024}
			const maxCacheBytes = 8 << 20
			if entry.size <= maxCacheBytes {
				cache.Lock()
				for len(cache.order) > 0 && (len(cache.order) >= 64 || cache.bytes+entry.size > maxCacheBytes) {
					oldest := cache.order[0]
					cache.order = cache.order[1:]
					cache.bytes -= cache.entries[oldest].size
					delete(cache.entries, oldest)
				}
				cache.entries[key] = entry
				cache.order = append(cache.order, key)
				cache.bytes += entry.size
				cache.Unlock()
			}
			return entry, nil
		})
		if err != nil {
			return nil, err
		}
		entry = value.(cachedBindings)
	}
	return cloneProgramBindings(entry.bindings), nil
}
