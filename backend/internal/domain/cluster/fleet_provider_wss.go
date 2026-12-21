package cluster

import (
	"context"

	"backend/internal/fleetlink"
)

func wssProvider() fleetProvider {
	return fleetProvider{
		name: fleetlink.WSS,
		dial: (*Service).dialManagementWSS,
		data: storageTransport{
			send: (*Service).sendStorageWSS, receipt: receiptInline, probe: true,
			stop: func(s *Service) { s.data.close() },
		},
	}
}

func (s *Service) dialManagementWSS(ctx context.Context, channel fleetlink.Channel, target sessionTarget) (fleetlink.Transport, error) {
	if channel != fleetlink.ManagementChannel {
		return nil, ErrInvalid
	}
	tr, _, err := s.newFleetTransport(ctx, target.origin+fleetlink.Path)
	if err != nil {
		return nil, err
	}
	return fleetlink.DialWSS(ctx, target.origin, target.session, tr.TLSClientConfig, tr.DialContext)
}
