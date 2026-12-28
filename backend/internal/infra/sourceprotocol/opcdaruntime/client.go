package opcdaruntime

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/RedTeamPentesting/adauth"
	"github.com/RedTeamPentesting/adauth/dcerpcauth"
	"github.com/oiweiwei/go-msrpc/dcerpc"
	"github.com/oiweiwei/go-msrpc/midl/uuid"
	"github.com/oiweiwei/go-msrpc/msrpc/dcetypes"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/iactivation/v0"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/iobjectexporter/v0"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/iremunknown/v0"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/oaut"
	"github.com/oiweiwei/go-msrpc/msrpc/dtyp"
	"github.com/oiweiwei/go-msrpc/msrpc/erref/hresult"
	"github.com/oiweiwei/go-msrpc/msrpc/well_known"
	"github.com/oiweiwei/go-opcda/opc/opcda"
	opcclient "github.com/oiweiwei/go-opcda/opc/opcda/client"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcserver/v0"
	"github.com/oiweiwei/go-opcda/opc/opcda/iopcsyncio/v0"
)

// Config contains the DCOM target and credentials. Credentials must be
// supplied from the source credential store and must not be logged.
type Config struct {
	Host     string
	CLSID    string
	Username string
	Password string
	Timeout  time.Duration
}

func targetCredentials(ctx context.Context, cfg Config) (*adauth.Credential, *adauth.Target, error) {
	user := strings.TrimSpace(cfg.Username)
	host := strings.TrimSpace(cfg.Host)
	// adauth infers an omitted Windows domain from the target hostname. For IP
	// literals that performs reverse DNS and fails with SOURCE_DNS_FAILED on
	// networks without PTR records. Local NTLM accounts use .\username, while
	// explicit DOMAIN\user or user@domain values remain unchanged.
	if net.ParseIP(strings.Trim(host, "[]")) != nil && !strings.ContainsAny(user, "@\\/") {
		user = `.\` + user
	}
	credentials := &adauth.Options{User: user, Password: cfg.Password}
	creds, target, err := credentials.WithTarget(ctx, "host", host)
	if err != nil {
		return nil, nil, fmt.Errorf("opcda: prepare credentials: %w", err)
	}
	return creds, target, nil
}

// Client owns a DCOM connection and serializes operations on its remote object.
type Client struct {
	mu         sync.Mutex
	scm        dcerpc.Conn
	conn       dcerpc.Conn
	this       *dcom.ORPCThis
	serverIPID *dcom.IPID
	unknown    *dcom.IPID
	opc        opcclient.Client
	auth       dcerpc.Option
	cancel     context.CancelFunc
	closed     bool
	group      *opcGroup
	// browseNested records whether the server-side browse position may have
	// moved below the address-space root. OPC DA keeps that cursor on the
	// server object, so an empty branch must explicitly walk back up.
	browseNested bool
}

// Connect activates the configured OPC DA server using authenticated TCP
// DCOM with packet privacy. The context controls the connection attempt.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	return connect(ctx, cfg, nil)
}

func connect(ctx context.Context, cfg Config, dialer dcerpc.Dialer) (*Client, error) {
	if strings.TrimSpace(cfg.Host) == "" || strings.TrimSpace(cfg.CLSID) == "" || cfg.Username == "" || cfg.Password == "" || cfg.Timeout <= 0 {
		return nil, fmt.Errorf("opcda: host, CLSID, credentials and positive timeout are required")
	}
	classID, err := uuid.Parse(cfg.CLSID)
	if err != nil {
		return nil, fmt.Errorf("opcda: invalid CLSID: %w", err)
	}
	// DCOM transports live beyond the request that first opens the Source.
	// Propagate cancellation during activation only; after success the lease
	// owns cancellation until Close, while individual calls use their own ctx.
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	connected := false
	defer func() {
		stop()
		if !connected {
			cancel()
		}
	}()
	ctx = lifetime
	creds, target, err := targetCredentials(ctx, cfg)
	if err != nil {
		return nil, err
	}
	opts, err := dcerpcauth.AuthenticationOptions(ctx, creds, target, &dcerpcauth.Options{DisableSPNEGO: true})
	if err != nil {
		return nil, fmt.Errorf("opcda: prepare authentication: %w", err)
	}
	opts = append(opts, dcerpc.WithNewTransport(), dcerpc.WithTimeout(cfg.Timeout), well_known.EndpointMapper())
	if dialer != nil {
		opts = append(opts, dcerpc.WithDialer(dialer))
	}
	c := &Client{auth: dcerpc.WithSeal()}
	c.scm, err = dcerpc.Dial(ctx, target.Address(), opts...)
	if err != nil {
		return nil, fmt.Errorf("opcda: dial endpoint mapper: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			c.close(ctx)
		}
	}()
	exporter, err := iobjectexporter.NewObjectExporterClient(ctx, c.scm, c.auth)
	if err != nil {
		return nil, fmt.Errorf("opcda: object exporter: %w", err)
	}
	server, err := exporter.ServerAlive2(ctx, &iobjectexporter.ServerAlive2Request{})
	if err != nil {
		return nil, fmt.Errorf("opcda: server alive: %w", err)
	}
	activation, err := iactivation.NewActivationClient(ctx, c.scm, c.auth)
	if err != nil {
		return nil, fmt.Errorf("opcda: activation client: %w", err)
	}
	result, err := activation.RemoteActivation(ctx, &iactivation.RemoteActivationRequest{
		ORPCThis: &dcom.ORPCThis{Version: server.COMVersion}, ClassID: dtyp.GUIDFromUUID(classID),
		IIDs: []*dcom.IID{iopcserver.ServerIID}, RequestedProtocolSequences: []uint16{uint16(dcetypes.ProtocolTCP)},
	})
	if err != nil {
		return nil, fmt.Errorf("opcda: activation: %w", err)
	}
	if result.HResult != 0 {
		return nil, fmt.Errorf("opcda: activation: %w", hresult.FromCode(uint32(result.HResult)))
	}
	if result.OXIDBindings == nil || result.RemoteUnknown == nil || len(result.InterfaceData) == 0 || result.InterfaceData[0] == nil || result.InterfaceData[0].IPID() == nil {
		return nil, fmt.Errorf("opcda: activation returned incomplete object information")
	}
	c.conn, err = dcerpc.Dial(ctx, target.Address(), append(opts, tcpEndpointOptions(result.OXIDBindings, target.Address())...)...)
	if err != nil {
		return nil, fmt.Errorf("opcda: dial object exporter: %w", err)
	}
	c.this = &dcom.ORPCThis{Version: server.COMVersion}
	c.serverIPID, c.unknown = result.InterfaceData[0].IPID(), result.RemoteUnknown
	c.opc, err = opcclient.NewClient(ctx, c.conn, c.auth)
	if err != nil {
		return nil, fmt.Errorf("opcda: client: %w", err)
	}
	if !stop() || ctx.Err() != nil {
		return nil, context.Canceled
	}
	c.cancel = cancel
	connected = true
	ok = true
	return c, nil
}

func (c *Client) queryInterface(ctx context.Context, object *dcom.IPID, iid *dcom.IID) (*dcom.IPID, error) {
	client, err := iremunknown.NewRemoteUnknownClient(ctx, c.conn, c.auth)
	if err != nil {
		return nil, err
	}
	res, err := client.RemoteQueryInterface(ctx, &iremunknown.RemoteQueryInterfaceRequest{
		This: c.this, IPID: object.GUID(), ReferencesCount: 1, IIDsCount: 1, IIDs: []*dcom.IID{iid},
	}, dcom.WithIPID(c.unknown))
	if err != nil {
		return nil, err
	}
	if len(res.QueryInterfaceResults) == 0 || res.QueryInterfaceResults[0] == nil {
		return nil, fmt.Errorf("opcda: query interface returned no result")
	}
	r := res.QueryInterfaceResults[0]
	if r.HResult != 0 {
		return nil, hresult.FromCode(uint32(r.HResult))
	}
	if r.Std == nil || r.Std.IPID == nil {
		return nil, fmt.Errorf("opcda: query interface returned no IPID")
	}
	return r.Std.IPID, nil
}

// Read reads the requested item IDs through the shared group. Every item
// retains its own HRESULT, raw quality and source time.
func (c *Client) Read(ctx context.Context, itemIDs []string) ([]Reading, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || len(itemIDs) == 0 || len(itemIDs) > 1024 {
		return nil, fmt.Errorf("opcda: client closed or invalid item count")
	}
	for _, item := range itemIDs {
		if strings.TrimSpace(item) == "" {
			return nil, fmt.Errorf("opcda: empty item ID")
		}
	}
	handles, itemErrors, added, err := c.ensureHandles(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	group, err := c.getGroup(ctx)
	if err != nil {
		return nil, err
	}
	readings := make([]Reading, len(itemIDs))
	activeHandles := make([]uint32, 0, len(itemIDs))
	indices := make([]int, 0, len(itemIDs))
	for i, id := range itemIDs {
		readings[i] = NewReading(id, nil, 0, time.Time{}, itemErrors[i])
		if itemErrors[i] < 0 {
			continue
		}
		activeHandles, indices = append(activeHandles, handles[i]), append(indices, i)
	}
	if len(activeHandles) == 0 {
		return readings, nil
	}
	if added {
		// Let the group perform its first update for newly added items.
		// Cancellation must interrupt the wait so shutdown is not delayed.
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	result, err := group.sync.Read(ctx, &iopcsyncio.ReadRequest{This: c.this, Source: opcda.DataSourceDevice, Count: uint32(len(activeHandles)), Server: activeHandles})
	if err != nil {
		return nil, fmt.Errorf("opcda: read: %w", err)
	}
	if len(result.Errors) != len(activeHandles) || len(result.ItemValues) != len(activeHandles) {
		return nil, fmt.Errorf("opcda: invalid read response")
	}
	for j, i := range indices {
		state := result.ItemValues[j]
		if state == nil {
			if result.Errors[j] >= 0 {
				return nil, fmt.Errorf("opcda: missing item state")
			}
			readings[i] = NewReading(itemIDs[i], nil, 0, time.Time{}, result.Errors[j])
			continue
		}
		var timestamp time.Time
		if state.Timestamp != nil {
			timestamp = state.Timestamp.AsTime()
		}
		value := decodeVariantValue(state.DataValue)
		readings[i] = NewReading(itemIDs[i], value, state.Quality, timestamp, result.Errors[j])
	}
	return readings, nil
}

func decodeVariantValue(v *oaut.Variant) any {
	if v == nil || v.VarUnion == nil {
		return nil
	}
	value := v.VarUnion.GetValue()
	if v.VT == uint16(oaut.VarEnumBool) {
		switch b := value.(type) {
		case bool:
			return b
		case int16:
			return b != 0
		case int32:
			return b != 0
		}
	}
	if str, ok := value.(*oaut.String); ok {
		if str == nil {
			return nil
		}
		return str.Data
	}
	return value
}

func (c *Client) close(ctx context.Context) {
	if c.cancel != nil {
		defer c.cancel()
	}
	if c.conn != nil {
		_ = c.conn.Close(ctx)
	}
	if c.scm != nil {
		_ = c.scm.Close(ctx)
	}
}

// Close releases both DCOM connections. It is safe to call more than once.
func (c *Client) Close(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.close(ctx)
	}
}
