package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/zeromicro/go-zero/core/logx"
)

const (
	maxRecordStreamBatchItems = 4096
	defaultUnnegotiatedClaim  = 2048
	defaultStorageSampleItems = 10240
	storageRequestBytes       = 8 << 20
	legacyStorageRequestBytes = 768 << 10
)

type storageBatchLimits struct {
	Record          int  `json:"record"`
	Sample          int  `json:"sample"`
	Stream          int  `json:"stream"`
	MaxRequestBytes int  `json:"maxRequestBytes"`
	Zstd            bool `json:"zstd,omitempty"`
}

type storagePeerLimits struct {
	limits         storageBatchLimits
	expires        time.Time
	retryAt        time.Time
	memberReceipts bool
	memberExpires  time.Time
}

// Capability probes and data sends share a destination. A probe may fall
// back to local limits, but its Retry-After still applies to the next send.
func (s *Service) deferStoragePeer(conn storageConnection, delay time.Duration) {
	if delay <= 0 {
		return
	}
	until := time.Now().Add(delay)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storagePeers == nil {
		s.storagePeers = make(map[storageConnection]storagePeerLimits)
	}
	peer := s.storagePeers[conn]
	if until.After(peer.retryAt) {
		peer.retryAt = until
		s.storagePeers[conn] = peer
	}
}

var defaultStorageBatchLimits = storageBatchLimits{Record: 512, Sample: defaultStorageSampleItems, Stream: 512, MaxRequestBytes: storageRequestBytes}
var legacyStorageBatchLimits = storageBatchLimits{Record: legacyStorageBatchSize, Sample: legacyStorageBatchSize, Stream: legacyStorageBatchSize, MaxRequestBytes: legacyStorageRequestBytes}

func loadStorageBatchLimits() storageBatchLimits {
	limits := defaultStorageBatchLimits
	limits.Record = storageBatchEnv("FLEET_STORAGE_RECORD_BATCH_SIZE", limits.Record, maxRecordStreamBatchItems)
	limits.Sample = storageBatchEnv("FLEET_STORAGE_SAMPLE_BATCH_SIZE", limits.Sample, repo.MaxCollectionStorageSampleBatch)
	limits.Stream = storageBatchEnv("FLEET_STORAGE_STREAM_BATCH_SIZE", limits.Stream, maxRecordStreamBatchItems)
	return limits
}

func storageBatchEnv(key string, fallback, maximum int) int {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < legacyStorageBatchSize || n > maximum {
		logx.Errorf("%s must be between %d and %d; using %d", key, legacyStorageBatchSize, maximum, fallback)
		return fallback
	}
	return n
}

func (s *Service) storageBatches() storageBatchLimits {
	limits := s.storageLimits
	if limits.MaxRequestBytes == 0 {
		limits = defaultStorageBatchLimits
	}
	limits.Zstd = true
	return limits
}

// Bound the first queue lease before the destination advertises its page size.
func (limits storageBatchLimits) unnegotiatedSampleSize() int {
	if limits.Sample > maxRecordStreamBatchItems {
		return defaultUnnegotiatedClaim
	}
	return limits.Sample
}

func (s *Service) storageSendLimits(conn storageConnection) storageBatchLimits {
	return s.storageSendLimitsWithFallback(conn, legacyStorageRequestBytes)
}

func (s *Service) storageSendLimitsWithFallback(conn storageConnection, maxBytes int) storageBatchLimits {
	local := s.storageBatches()
	now := time.Now()
	s.mu.Lock()
	peer := s.storagePeers[conn]
	s.mu.Unlock()
	limits := legacyStorageBatchLimits
	limits.MaxRequestBytes = maxBytes
	if now.Before(peer.expires) {
		limits = peer.limits
	}
	return storageBatchLimits{
		Record: min(local.Record, limits.Record), Sample: min(local.Sample, limits.Sample),
		Stream: min(local.Stream, limits.Stream), MaxRequestBytes: min(local.MaxRequestBytes, limits.MaxRequestBytes),
		Zstd: limits.Zstd,
	}
}

type storagePeerCapabilities struct {
	Limits               storageBatchLimits `json:"limits"`
	SupportedReceiptMode string             `json:"supportedReceiptMode"`
	ReceiptMode          string             `json:"receiptMode"`
}

func (s *Service) observeStoragePeerLimits(conn storageConnection, raw json.RawMessage) {
	var response storagePeerCapabilities
	if json.Unmarshal(raw, &response) == nil {
		s.rememberStoragePeerLimits(conn, response)
	}
}

func (s *Service) rememberStoragePeerLimits(conn storageConnection, response storagePeerCapabilities) {
	limits := response.Limits
	if limits.Record < legacyStorageBatchSize || limits.Sample < legacyStorageBatchSize ||
		limits.Stream < legacyStorageBatchSize || limits.MaxRequestBytes < legacyStorageRequestBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storagePeers == nil {
		s.storagePeers = make(map[storageConnection]storagePeerLimits)
	}
	peer := s.storagePeers[conn]
	peer.limits = limits
	// Stream acknowledgements share the limits cache. Only a Collection
	// response advertises member receipts.
	if response.SupportedReceiptMode == storageMemberMode || response.ReceiptMode == storageMemberMode {
		peer.memberReceipts = true
		peer.memberExpires = time.Now().Add(5 * time.Minute)
	}
	peer.expires = time.Now().Add(5 * time.Minute)
	s.storagePeers[conn] = peer
}

func (s *Service) storageMemberReceipts(ctx context.Context, conn storageConnection, target string) bool {
	s.mu.Lock()
	peer := s.storagePeers[conn]
	s.mu.Unlock()
	if time.Now().Before(peer.memberExpires) {
		return peer.memberReceipts
	}
	return s.probeStorageCollectionCapabilities(ctx, conn, target).memberReceipts
}

func (s *Service) storageCollectionLimits(ctx context.Context, conn storageConnection, target string) storageBatchLimits {
	now := time.Now()
	s.mu.Lock()
	peer := s.storagePeers[conn]
	s.mu.Unlock()
	if !now.Before(peer.expires) && !now.Before(peer.memberExpires) {
		s.probeStorageCollectionCapabilities(ctx, conn, target)
	}
	return s.storageSampleSendLimits(conn)
}

// Both updated Sample receivers have the same fixed request ceiling. A failed
// numeric probe must not turn the older Record ceiling into a permanent rejection.
func (s *Service) storageSampleSendLimits(conn storageConnection) storageBatchLimits {
	return s.storageSendLimitsWithFallback(conn, storageRequestBytes)
}

func (s *Service) probeStorageCollectionCapabilities(ctx context.Context, conn storageConnection, target string) storagePeerLimits {
	// Refresh numerical limits independently of a data write. The existing
	// member probe cooldown bounds retries; Sample sends do not depend on it.
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	raw, err := s.callStorageConsumer(bounded, conn, "storage.target", target, "", map[string]any{"action": "capabilities"})
	// The best-effort probe has no outbox retry of its own. Without a
	// server hint, defer the fallback write by the first busy interval.
	if storagePeerBusy(err) && sampleRetryHint(err) == 0 {
		s.deferStoragePeer(conn, time.Second)
	}
	var response storagePeerCapabilities
	if err == nil && json.Unmarshal(raw, &response) == nil {
		s.rememberStoragePeerLimits(conn, response)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storagePeers == nil {
		s.storagePeers = make(map[storageConnection]storagePeerLimits)
	}
	peer := s.storagePeers[conn]
	if !time.Now().Before(peer.memberExpires) {
		peer.memberReceipts = false
		peer.memberExpires = time.Now().Add(time.Minute)
	}
	s.storagePeers[conn] = peer
	return peer
}

func (s *Service) resetStoragePeerLimits(conn storageConnection, err error) {
	var peer *fleetPeerError
	var fault *unsv2.Fault
	rejected := errors.As(err, &peer) && (peer.Status == http.StatusRequestEntityTooLarge ||
		peer.Code == "STREAM_OUTPUT_INVALID_REQUEST" || peer.Code == "FLEET_STORAGE_REJECTED")
	if rejected || errors.As(err, &fault) && fault.Code == "INVALID_REQUEST" {
		s.mu.Lock()
		// A concurrent schema rejection invalidates capabilities only.
		if until := s.storagePeers[conn].retryAt; time.Now().Before(until) {
			s.storagePeers[conn] = storagePeerLimits{retryAt: until}
		} else {
			delete(s.storagePeers, conn)
		}
		s.mu.Unlock()
	}
}

func storageTargetPayload(action string, deliveries any) map[string]any {
	return map[string]any{"action": action, "deliveries": deliveries}
}

func storageRequestSize(target, action string) int {
	return len(storageJSON(map[string]any{
		"resourceId": target, "payload": storageTargetPayload(action, []any{}),
	}))
}
