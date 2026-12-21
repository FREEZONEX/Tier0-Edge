package opcuaruntime

import (
	"context"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// session is the OPC UA surface the adapter needs. It is small on purpose so
// the behavior above it is tested against scripted fakes, and thin so the real
// client satisfies it without logic of its own.
type session interface {
	Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error)
	Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error)
	BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error)
	Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error)
	Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error)
	NamespaceArray(ctx context.Context) ([]string, error)
	Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error)
}

// subscription is a created subscription. Its monitored items report on the
// channel that was passed to Subscribe.
type subscription interface {
	Monitor(ctx context.Context, items ...*ua.MonitoredItemCreateRequest) (*ua.CreateMonitoredItemsResponse, error)
	Unmonitor(ctx context.Context, ids ...uint32) (*ua.DeleteMonitoredItemsResponse, error)
	Cancel(ctx context.Context) error
}

// connection is one authenticated session together with its cleanup.
type connection interface {
	session
	RevisedTimeout() time.Duration
	Close(ctx context.Context) error
}

// Lease lets a connection report that it is no longer usable. Generation
// identifies the connection in diagnostics.
type Lease struct {
	Generation uint64
	Invalidate func()
}

// Connector opens a session for one Source.
type Connector interface {
	Connect(ctx context.Context, body Request, lease Lease) (connection, error)
}
