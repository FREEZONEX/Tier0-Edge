package sourceprotocol

import (
	"context"
	"time"

	"backend/internal/domain/sourcestream"
)

func (r *Runtime) OPCDAServers(ctx context.Context, endpoint, username, secret string, timeout time.Duration) ([]sourcestream.OPCDAServer, error) {
	driver, ok := r.drivers[sourcestream.OPCDA].(interface {
		OPCDAServers(context.Context, string, string, string, time.Duration) ([]sourcestream.OPCDAServer, error)
	})
	if !ok {
		return nil, sourcestream.ErrUnavailable
	}
	return driver.OPCDAServers(ctx, endpoint, username, secret, timeout)
}
