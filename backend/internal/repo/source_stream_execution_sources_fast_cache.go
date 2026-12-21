package repo

import "sync"

const maxExecutionSourcesFastCacheBytes = 16 << 20
const maxExecutionSourcesFastCacheSources = 8

type executionSourceIdentity struct {
	id, configRevision, deletedAt int64
	protocol, desiredState        string
	document, resources           string
}

type executionSourcesIdentity struct {
	version StreamVersion
	count   int
	sources [maxExecutionSourcesFastCacheSources]executionSourceIdentity
}

var verifiedExecutionSources = struct {
	sync.Mutex
	entries map[executionSourcesIdentity]int
	order   []executionSourcesIdentity
	bytes   int
}{entries: make(map[executionSourcesIdentity]int)}

func executionSourcesCacheKey(version StreamVersion, sources []Source) (executionSourcesIdentity, int, bool) {
	var key executionSourcesIdentity
	if len(version.ProgramManifest) < 64<<10 || len(sources) > len(key.sources) {
		return key, 0, false
	}
	key.version, key.count = version, len(sources)
	size := len(version.Document) + len(version.ProgramManifest) + len(version.SourceManifest)
	for i, source := range sources {
		key.sources[i] = executionSourceIdentity{id: source.ID, configRevision: source.ConfigRevision, deletedAt: source.DeletedAt,
			protocol: source.Protocol, desiredState: source.DesiredState, document: source.Document, resources: source.Resources}
		size += len(source.Protocol) + len(source.DesiredState) + len(source.Document) + len(source.Resources)
	}
	return key, size, size <= maxExecutionSourcesFastCacheBytes
}

func executionSourcesCacheContains(key executionSourcesIdentity) bool {
	verifiedExecutionSources.Lock()
	defer verifiedExecutionSources.Unlock()
	_, found := verifiedExecutionSources.entries[key]
	return found
}

func executionSourcesCacheAdd(key executionSourcesIdentity, size int) {
	cache := &verifiedExecutionSources
	cache.Lock()
	defer cache.Unlock()
	if _, found := cache.entries[key]; found {
		return
	}
	for len(cache.order) > 0 && (len(cache.order) >= 128 || cache.bytes+size > maxExecutionSourcesFastCacheBytes) {
		old := cache.order[0]
		cache.bytes -= cache.entries[old]
		delete(cache.entries, old)
		cache.order[0] = executionSourcesIdentity{}
		cache.order = cache.order[1:]
	}
	cache.entries[key] = size
	cache.order = append(cache.order, key)
	cache.bytes += size
}
