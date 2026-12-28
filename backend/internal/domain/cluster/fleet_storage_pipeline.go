package cluster

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"

	"backend/internal/domain/unsv2"
	"backend/internal/fleetlink"
)

// Bound the actual encoded data outstanding even when the adaptive window grows.
const storageSampleInFlightBytes = 16 << 20

func storageSampleWindowKey(conn storageConnection) string {
	return conn.CenterID + "\x00" + conn.NodeID + "\x00" + conn.endpoint() + "\x00" + conn.CenterTLSFingerprint
}

func storagePeerBusy(err error) bool {
	var peer *fleetPeerError
	return errors.As(err, &peer) && (peer.Status == http.StatusTooManyRequests ||
		peer.Code == "FLEET_STORAGE_BUSY" || peer.Code == "FLEET_SAMPLE_APPEND_BUSY" || peer.Code == "FLEET_BUSY")
}

// Observe each actual data attempt once, before receipt persistence or a
// follow-up lookup. A responsive peer breaks a timeout streak even at low load.
// Only durable acknowledgements under load can increase the window.
func (s *Service) observeStorageTransport(ctx context.Context, conn storageConnection, err error) {
	var peer *fleetPeerError
	var fault *unsv2.Fault
	var revision *FleetRevisionConflict
	var op *net.OpError
	var sample storageWindowSample
	switch {
	case storagePeerBusy(err):
		s.deferStoragePeer(conn, sampleRetryHint(err))
		sample.Congestion = storageWindowBusy
	case err == nil, errors.As(err, &peer) && peer.responded, errors.As(err, &fault), errors.As(err, &revision):
		sample.TransportOK = true
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, fleetlink.ErrDataNotSent):
		return
	case errors.Is(err, errStorageReplyLost) && (errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)),
		errors.As(err, &op) && op.Timeout():
		sample.Congestion = storageWindowTimeout
	case errors.Is(err, fleetlink.ErrOffline), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, net.ErrClosed), errors.As(err, &op):
		sample.Congestion = storageWindowDisconnected
	default:
		return
	}
	s.storageWindow.Observe(storageSampleWindowKey(conn), sample)
}
