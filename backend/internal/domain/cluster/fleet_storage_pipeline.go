package cluster

import (
	"context"
	"errors"
	"net/http"
)

// Bound the actual encoded data outstanding even when the adaptive window grows.
const storageSampleInFlightBytes = 16 << 20

func storageSampleWindowKey(conn storageConnection) string {
	return conn.CenterID + "\x00" + conn.NodeID + "\x00" + conn.endpoint() + "\x00" + conn.CenterTLSFingerprint
}

func storageDeliveryCongestion(ctx context.Context, err error) storageWindowCongestion {
	var peer *fleetPeerError
	if errors.As(err, &peer) && (peer.Status == http.StatusTooManyRequests ||
		peer.Status == http.StatusServiceUnavailable && peer.Code == "FLEET_STORAGE_BUSY") {
		return storageWindowBusy
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return storageWindowTimeout
	}
	return 0
}
