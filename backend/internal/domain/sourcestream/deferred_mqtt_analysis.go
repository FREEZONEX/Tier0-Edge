package sourcestream

import (
	"crypto/sha256"
	"slices"
	"sync"

	"backend/internal/streamexec"
)

type deferredProgramDescription struct {
	code    string
	aliases map[string]streamexec.ProgramSource
}

var deferredProgramCache = struct {
	sync.Mutex
	entries map[[32]byte]deferredProgramDescription
	order   [][32]byte
	bytes   int
	sizes   map[[32]byte]int
}{entries: make(map[[32]byte]deferredProgramDescription), sizes: make(map[[32]byte]int)}

func cloneDeferredProgramDescription(value deferredProgramDescription) deferredProgramDescription {
	cloned := deferredProgramDescription{code: value.code, aliases: make(map[string]streamexec.ProgramSource, len(value.aliases))}
	for alias, source := range value.aliases {
		source.Resources = slices.Clone(source.Resources)
		cloned.aliases[alias] = source
	}
	return cloned
}

func describeDeferredProgram(def StreamDefinition) (deferredProgramDescription, bool) {
	if !def.IsCompleteProgram() || def.validateProgramBindings() != nil {
		return deferredProgramDescription{}, false
	}
	return deferredProgramDescription{code: def.Script.Code, aliases: def.sourceAliases()}, true
}

func cachedDeferredProgramDescription(document string) (deferredProgramDescription, bool) {
	decode := func() (deferredProgramDescription, bool) {
		var def StreamDefinition
		if decodeStoredProgram([]byte(document), &def) != nil {
			return deferredProgramDescription{}, false
		}
		return describeDeferredProgram(def)
	}
	if len(document) < 64<<10 || len(document) > 4<<20 {
		return decode()
	}
	key := sha256.Sum256([]byte(document))
	cache := &deferredProgramCache
	cache.Lock()
	defer cache.Unlock()
	if found, ok := cache.entries[key]; ok {
		return cloneDeferredProgramDescription(found), true
	}
	value, ok := decode()
	if !ok {
		return deferredProgramDescription{}, false
	}
	const maxBytes = 32 << 20
	size := len(document) * 4
	for len(cache.order) >= 16 || cache.bytes+size > maxBytes {
		oldest := cache.order[0]
		cache.order = cache.order[1:]
		cache.bytes -= cache.sizes[oldest]
		delete(cache.sizes, oldest)
		delete(cache.entries, oldest)
	}
	cache.entries[key] = value
	cache.sizes[key] = size
	cache.order = append(cache.order, key)
	cache.bytes += size
	return cloneDeferredProgramDescription(value), true
}
