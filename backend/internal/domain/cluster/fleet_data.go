package cluster

import (
	"context"
	"encoding/json"
	"errors"

	"backend/internal/fleetlink"
)

type storageReceiptMode uint8

const (
	receiptByPolling storageReceiptMode = iota + 1
	receiptInline
)

// Data transports own their receipt semantics and connection pools. A
// successful transport write alone can never advance the Sample outbox.
type storageTransport struct {
	name    string
	send    func(*Service, context.Context, storageConnection, string, string, []byte, int) (json.RawMessage, error)
	receipt storageReceiptMode
	probe   bool
	// Cancel sockets before waiting for workers. Release idle pools afterwards.
	stop      func(*Service)
	closeIdle func(*Service)
	page      func(*Service, context.Context, storageConnection) (context.Context, func(), error)
	window    func(*Service, context.Context, storageConnection) (context.Context, error)
}

var errStorageReplyLost = errors.New("Fleet data response unavailable")

func (s *Service) storageTransport(c storageConnection) storageTransport {
	return enterpriseFleet.storage(c, s.cfg.DataTransport)
}

// Only the two legacy HTTP operations share the storage token helper.
// An unrecognized data operation must never reroute to an HTTP endpoint.
func (r fleetProviders) storageRequest(c storageConnection, mode, scope string) storageTransport {
	t := r.storage(c, mode)
	if t.send == nil || dataPath(scope) != "" {
		return t
	}
	if scope == "alarms.ingest" || scope == FleetHeartbeatScope && c.ManagementTransport == "" {
		return r.adapters[fleetlink.HTTPS].data
	}
	return storageTransport{}
}

// Explicit overrides also apply to retained batches. Only a legacy cloud
// registration is pinned to its original HTTPS data endpoint.
func (r fleetProviders) storage(c storageConnection, mode string) storageTransport {
	if !validChannels(r.registry, c) || mode != "" && mode != "auto" && !r.registry.Supports(mode, fleetlink.DataChannel) {
		return storageTransport{}
	}
	switch {
	case c.CenterType == "cloud" && c.ManagementTransport == "":
		mode = fleetlink.HTTPS
	case mode == "" || mode == "auto":
		switch {
		case c.Channels.Data != "":
			mode = c.Channels.Data
		case c.ManagementTransport != "":
			mode = fleetlink.WSS
		default:
			mode = fleetlink.HTTPS
		}
	}
	return r.adapters[mode].data
}

func supportsDataSocket(c storageConnection) bool {
	return validStorageChannels(c) && (c.CenterType != "cloud" || c.ManagementTransport != "")
}

// Validate archived connections as well as the active one before exchanging
// any token. Only pre-plan enterprise sessions may lack a signed outbound plan.
func validStorageChannels(c storageConnection) bool {
	return validChannels(fleetlink.Providers(), c)
}

func validChannels(registry fleetlink.Registry, c storageConnection) bool {
	if c.Channels == (fleetlink.Plan{}) {
		return c.ManagementTransport == "" || c.CenterType != "cloud" && registry.Supports(c.ManagementTransport, fleetlink.ManagementChannel)
	}
	return c.Channels.Management == c.ManagementTransport && registry.Valid(c.Channels) &&
		(c.CenterType != "cloud" || cloudOutboundAllowed(c.ManagementTransport, c.Channels.External))
}

func (s *Service) probeStorageTransport(ctx context.Context, c storageConnection) error {
	t := s.storageTransport(c)
	if c.CenterID == "" || c.NodeID == "" || c.endpoint() == "" || t.send == nil {
		return ErrUnauthorized
	}
	ctx = context.WithValue(ctx, fleetTLSTargetKey{}, fleetTLSTarget{origin: c.endpoint(), pin: c.CenterTLSFingerprint})
	token, _, err := s.exchangeFleetPeerToken(ctx, c.endpoint(), c.NodeID, "storage.definition", "node", "", c.RegisteredAt, false)
	if err != nil {
		return err
	}
	if !t.probe {
		return nil
	}
	raw, err := t.send(s, ctx, c, "storage.probe", token, []byte("{}"), fleetResponseBytes)
	if err != nil {
		return err
	}
	if string(raw) != "true" {
		return ErrInvalid
	}
	return nil
}
