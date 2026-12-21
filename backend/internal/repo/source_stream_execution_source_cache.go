package repo

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"sync"

	"golang.org/x/sync/singleflight"
)

var verifiedProgramSourceContracts = struct {
	sync.Mutex
	entries map[[32]byte]struct{}
	order   [][32]byte
	flight  singleflight.Group
}{entries: make(map[[32]byte]struct{})}

func programSourceContractCacheKey(contract ProgramSourceContract, source Source) [32]byte {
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
	number(uint64(contract.SourceID))
	text(contract.SourceAlias)
	number(uint64(contract.ConfigRevision))
	text(contract.Protocol)
	text(contract.ConfigDigest)
	if contract.Resources == nil {
		number(0)
	} else {
		number(uint64(len(contract.Resources)) + 1)
	}
	for _, resource := range contract.Resources {
		text(resource.Ref)
		text(resource.Digest)
		if resource.Declared {
			number(1)
		} else {
			number(0)
		}
	}
	number(uint64(source.ID))
	number(uint64(source.ConfigRevision))
	number(uint64(source.DeletedAt))
	text(source.Protocol)
	text(source.DesiredState)
	text(source.Document)
	text(source.Resources)
	var key [32]byte
	copy(key[:], h.Sum(nil))
	return key
}

func validateLargeProgramSourceContract(contract ProgramSourceContract, source Source) error {
	key := programSourceContractCacheKey(contract, source)
	cache := &verifiedProgramSourceContracts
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
		if err := contract.validateUncached(source); err != nil {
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
