package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"context"
)

func (r *Runtime) OPCUAEndpoints(ctx context.Context, endpoint string) (sourcestream.OPCUAEndpointSecurity, error) {
	driver, ok := r.drivers[sourcestream.OPCUA].(*OPCUADriver)
	if !ok {
		return sourcestream.OPCUAEndpointSecurity{}, sourcestream.ErrUnavailable
	}
	if err := driver.prepareRead(ctx); err != nil {
		return sourcestream.OPCUAEndpointSecurity{}, err
	}
	var result sourcestream.OPCUAEndpointSecurity
	err := driver.call(ctx, "/endpoints", map[string]string{"endpoint": endpoint}, &result)
	if err == nil && (result.Endpoint != endpoint || result.SecurityMode != "SignAndEncrypt" || result.SecurityPolicy != "Basic256Sha256") {
		return result, ErrProtocol
	}
	return result, err
}
