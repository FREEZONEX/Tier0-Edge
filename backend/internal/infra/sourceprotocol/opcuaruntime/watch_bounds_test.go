package opcuaruntime

import (
	"strings"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
)

func stringDataValue(s string, at time.Time) *ua.DataValue {
	return &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueSourceTimestamp,
		Value:           ua.MustVariant(s),
		SourceTimestamp: at,
	}
}

func TestWatchChangedRejectsOversizedAndBoundsPendingBytes(t *testing.T) {
	item := &watchItem{
		resource: &sourcestream.NativeResource{ID: "ns=1;s=Big", Name: "Big"},
		identity: &pointIdentityResult{key: "pt-big", recordID: "rec-big"},
	}

	// 1. Oversized (> maxWireBody) event MUST fail immediately at enqueue without entering state.pending.
	s1 := &watchState{
		wake:         make(chan struct{}, 1),
		failed:       make(chan struct{}),
		pendingLimit: maxPendingEvents,
		sending:      true,
	}
	oversized := stringDataValue(strings.Repeat("x", maxWireBody+1024), time.UnixMilli(1))
	s1.changed(item, oversized)
	if count, bytes := s1.pendingStats(); count != 0 || bytes != 0 {
		t.Fatalf("oversized event must not be queued: count=%d bytes=%d", count, bytes)
	}
	detail := sourcestream.NativeErrorInfo(s1.err())
	if detail == nil || detail.Code != sourcestream.OPCUAWatchEventTooLarge {
		t.Fatalf("expected %s, got %v (detail=%+v)", sourcestream.OPCUAWatchEventTooLarge, s1.err(), detail)
	}

	// 2. Total queued bytes MUST be bounded by pendingBytesLimit even when item count < pendingLimit.
	s2 := &watchState{
		wake:              make(chan struct{}, 1),
		failed:            make(chan struct{}),
		pendingLimit:      maxPendingEvents,
		pendingBytesLimit: 100 * 1024,
		sending:           true,
	}
	chunk := stringDataValue(strings.Repeat("a", 40*1024), time.UnixMilli(2))
	s2.changed(item, chunk)
	s2.changed(item, chunk)
	if s2.err() != nil {
		t.Fatalf("first two chunks within byte budget failed: %v", s2.err())
	}
	s2.changed(item, chunk)
	detail = sourcestream.NativeErrorInfo(s2.err())
	if detail == nil || detail.Code != sourcestream.OPCUAWatchQueueFull {
		t.Fatalf("expected %s on pendingBytes overflow, got %v (detail=%+v)", sourcestream.OPCUAWatchQueueFull, s2.err(), detail)
	}
	if count, bytes := s2.pendingStats(); count != 2 || bytes > s2.byteLimit() {
		t.Fatalf("unexpected pending stats after byte overflow: count=%d bytes=%d limit=%d", count, bytes, s2.byteLimit())
	}
	// Draining frees pendingBytes back to 0.
	if _, ok := s2.next(); !ok {
		t.Fatal("expected first queued event")
	}
	if _, ok := s2.next(); !ok {
		t.Fatal("expected second queued event")
	}
	if count, bytes := s2.pendingStats(); count != 0 || bytes != 0 {
		t.Fatalf("expected empty stats after drain, got count=%d bytes=%d", count, bytes)
	}
}

func TestWatchBatchReleasesPendingBytes(t *testing.T) {
	item := &watchItem{
		resource: &sourcestream.NativeResource{ID: "ns=1;s=Batch", Name: "Batch"},
		identity: &pointIdentityResult{key: "pt-batch", recordID: "rec-batch"},
	}
	value := stringDataValue("batch", time.UnixMilli(1))
	size := len(encodeWatchEvent(item, value))
	state := &watchState{wake: make(chan struct{}, 1), failed: make(chan struct{}), pendingLimit: 10, pendingBytesLimit: 3 * size}
	for range 3 {
		state.changed(item, value)
	}
	if _, ok := state.nextBatch(2, maxWireBody); !ok {
		t.Fatal("expected first batch")
	}
	if count, bytes := state.pendingStats(); count != 1 || bytes != size {
		t.Fatalf("after partial drain: count=%d bytes=%d", count, bytes)
	}
	state.changed(item, value)
	state.changed(item, value)
	if state.err() != nil {
		t.Fatalf("released bytes not reusable: %v", state.err())
	}
	if _, ok := state.nextBatch(watchBatchSize, maxWireBody); !ok {
		t.Fatal("expected second batch")
	}
	if count, bytes := state.pendingStats(); count != 0 || bytes != 0 {
		t.Fatalf("after full drain: count=%d bytes=%d", count, bytes)
	}
}
