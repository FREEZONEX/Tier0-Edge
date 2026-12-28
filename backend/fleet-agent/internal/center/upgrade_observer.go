package center

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"

	"backend/internal/fleetprotocol"
)

// One observer per native listener. Only a request authenticated for this
// enrollment can start observation. Nothing runs when there is no operation.
type upgradeObserver struct {
	mu       sync.Mutex
	closed   bool
	latest   *fleetprotocol.LocalUpgrade
	stop     context.CancelFunc
	watching <-chan struct{}
}

// CurrentUpgrade is included only in the local Agent status. The Backend
// forwards changed results over the matching authenticated management link.
func CurrentUpgrade(nodeID string) *fleetprotocol.LocalUpgrade {
	nativeNetwork.RLock()
	n := nativeNetwork.active
	nativeNetwork.RUnlock()
	if n == nil {
		return nil
	}
	o := &n.upgrade
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.latest == nil || o.latest.NodeID != nodeID {
		return nil
	}
	return o.latest
}

func (o *upgradeObserver) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	if o.stop != nil {
		o.stop()
	}
	o.latest = nil
}

func (o *upgradeObserver) observe(b fleetprotocol.LocalUpgrade, v fleetprotocol.UpgradeOperation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || b.RegisteredAt <= 0 {
		return
	}
	old := o.latest
	if old != nil && old.CenterID == b.CenterID && old.RegisteredAt == b.RegisteredAt && old.InstallationID == b.InstallationID && old.NodeID == b.NodeID {
		previous := old.Operation
		if previous.OperationID == v.OperationID {
			if previous.UpdatedAt > v.UpdatedAt || (previous.State != "queued" && previous.State != "running") {
				return
			}
		} else if previous.UpdatedAt > v.UpdatedAt {
			return
		}
	}
	b.Operation = v
	o.latest = &b
	if o.stop != nil {
		o.stop()
		o.stop = nil
	}
	if v.State == "queued" || v.State == "running" {
		o.watch(b)
	}
}

// A lost reply does not prove that the supervisor rejected the start.
func (o *upgradeObserver) follow(b fleetprotocol.LocalUpgrade, id string, target *fleetprotocol.UpgradeVersion) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || b.RegisteredAt <= 0 || o.stop != nil {
		return
	}
	if latest := o.latest; latest != nil && latest.CenterID == b.CenterID && latest.NodeID == b.NodeID && latest.InstallationID == b.InstallationID && latest.RegisteredAt == b.RegisteredAt && latest.Operation.OperationID == id && latest.Operation.State != "running" && latest.Operation.State != "queued" {
		return
	}
	b.Operation = fleetprotocol.UpgradeOperation{OperationID: id, Target: target}
	o.watch(b)
}

func (o *upgradeObserver) watch(b fleetprotocol.LocalUpgrade) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	o.stop, o.watching = cancel, ctx.Done()
	go func() {
		defer func() {
			cancel()
			o.mu.Lock()
			defer o.mu.Unlock()
			if o.watching == ctx.Done() {
				o.stop, o.watching = nil, nil
			}
		}()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		failures := 0
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			result, ok := pollLocalUpgrade(ctx, b.Operation)
			o.mu.Lock()
			if ctx.Err() != nil || o.closed {
				o.mu.Unlock()
				return
			}
			if ok {
				failures = 0
				if result.UpdatedAt >= b.Operation.UpdatedAt {
					b.Operation = result
					snapshot := b
					o.latest = &snapshot
				}
			} else {
				failures++
			}
			if failures >= 8 || (ok && b.Operation.State != "queued" && b.Operation.State != "running") {
				o.mu.Unlock()
				return
			}
			o.mu.Unlock()
			timer.Reset(time.Second << min(failures, 4))
		}
	}()
}

func pollLocalUpgrade(ctx context.Context, prev fleetprotocol.UpgradeOperation) (fleetprotocol.UpgradeOperation, bool) {
	var result fleetprotocol.UpgradeOperation
	endpoint, token, ok := localUpgradeEndpoint("status")
	if !ok {
		return result, false
	}
	payload, _ := json.Marshal(fleetprotocol.UpgradeStatusRequest{OperationID: prev.OperationID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return result, false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := upgradeLocalClient.Do(req)
	if err != nil {
		return result, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 || json.Unmarshal(raw, &result) != nil || !validUpgradeReceipt(result, prev.OperationID, prev.Target) {
		return result, false
	}
	result.ErrorCode = safeUpgradeCode(result.ErrorCode)
	return result, true
}
