package cluster

import (
	"context"
	"encoding/json"
	"strings"

	"backend/internal/fleetlink"
)

func httpsProvider() fleetProvider {
	return fleetProvider{
		name: fleetlink.HTTPS,
		data: storageTransport{
			receipt:   receiptByPolling,
			closeIdle: (*Service).closeStoragePagePool,
			send:      (*Service).sendStorageHTTPS,
			page:      (*Service).storagePageTransport,
			window:    (*Service).reuseStoragePageTransport,
		},
	}
}

func (s *Service) sendStorageHTTPS(ctx context.Context, c storageConnection, scope, token string, body []byte, limit int) (json.RawMessage, error) {
	endpoint := strings.TrimRight(c.endpoint(), "/") + "/api/node/v1/fleet/execution/" + strings.ReplaceAll(scope, ".", "/")
	return s.fleetHTTPHeadersLimit(ctx, endpoint, token, body, nil, limit)
}
