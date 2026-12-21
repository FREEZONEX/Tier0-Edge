package opcdaruntime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/RedTeamPentesting/adauth"
	"github.com/RedTeamPentesting/adauth/dcerpcauth"
	"github.com/oiweiwei/go-msrpc/dcerpc"
	"github.com/oiweiwei/go-msrpc/midl/uuid"
	"github.com/oiweiwei/go-msrpc/msrpc/dcetypes"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/iactivation/v0"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/iobjectexporter/v0"
	"github.com/oiweiwei/go-msrpc/msrpc/dtyp"
	"github.com/oiweiwei/go-msrpc/msrpc/erref/hresult"
	"github.com/oiweiwei/go-msrpc/msrpc/well_known"
	"github.com/oiweiwei/go-opcda/opc/opccomn/iopcserverlist/v0"
	"github.com/oiweiwei/go-opcda/opc/sdk/comcat"
	ienumguid "github.com/oiweiwei/go-opcda/opc/sdk/comcat/ienumguid/v0"
)

const (
	opcEnumCLSID         = "13486D51-4821-11D2-A494-3CB306C10000"
	catidOPCDAServer10   = "63D5F432-CBE7-4BFD-B177-216CD05822C9"
	catidOPCDAServer20   = "63D5F433-CBE7-4BFD-B177-216CD05822C9"
	catidOPCDAServerBase = "63D5F432-CFE4-11D1-B2C8-0060083BA1FB"
)

// ServerInfo is one OPC DA server registered on the target host.
type ServerInfo struct {
	CLSID    string `json:"clsid"`
	ProgID   string `json:"progId,omitempty"`
	UserType string `json:"userType,omitempty"`
}

// ListServers enumerates OPC DA servers through the remote OPCEnum service.
// The configured CLSID is ignored; a separate DCOM object is activated for the
// well-known OPCEnum class.
func ListServers(ctx context.Context, cfg Config) ([]ServerInfo, error) {
	if strings.TrimSpace(cfg.Host) == "" || cfg.Username == "" || cfg.Password == "" || cfg.Timeout <= 0 {
		return nil, fmt.Errorf("opcda: host, credentials and positive timeout are required")
	}
	enumID, err := uuid.Parse(opcEnumCLSID)
	if err != nil {
		return nil, fmt.Errorf("opcda: invalid OPCEnum CLSID: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	ctx = lifetime

	credentials := &adauth.Options{User: cfg.Username, Password: cfg.Password}
	creds, target, err := credentials.WithTarget(ctx, "host", cfg.Host)
	if err != nil {
		return nil, fmt.Errorf("opcda: prepare credentials: %w", err)
	}
	opts, err := dcerpcauth.AuthenticationOptions(ctx, creds, target, &dcerpcauth.Options{DisableSPNEGO: true})
	if err != nil {
		return nil, fmt.Errorf("opcda: prepare authentication: %w", err)
	}
	opts = append(opts, dcerpc.WithNewTransport(), dcerpc.WithTimeout(cfg.Timeout), well_known.EndpointMapper())
	auth := dcerpc.WithSeal()
	scm, err := dcerpc.Dial(ctx, target.Address(), opts...)
	if err != nil {
		return nil, fmt.Errorf("opcda: dial endpoint mapper: %w", err)
	}
	defer func() { _ = scm.Close(context.Background()) }()

	exporter, err := iobjectexporter.NewObjectExporterClient(ctx, scm, auth)
	if err != nil {
		return nil, fmt.Errorf("opcda: object exporter: %w", err)
	}
	server, err := exporter.ServerAlive2(ctx, &iobjectexporter.ServerAlive2Request{})
	if err != nil {
		return nil, fmt.Errorf("opcda: server alive: %w", err)
	}
	activation, err := iactivation.NewActivationClient(ctx, scm, auth)
	if err != nil {
		return nil, fmt.Errorf("opcda: activation client: %w", err)
	}
	result, err := activation.RemoteActivation(ctx, &iactivation.RemoteActivationRequest{
		ORPCThis: &dcom.ORPCThis{Version: server.COMVersion}, ClassID: dtyp.GUIDFromUUID(enumID),
		IIDs: []*dcom.IID{iopcserverlist.ServerListIID}, RequestedProtocolSequences: []uint16{uint16(dcetypes.ProtocolTCP)},
	})
	if err != nil {
		return nil, fmt.Errorf("opcda: activate OPCEnum: %w", err)
	}

	if result.HResult != 0 {
		return nil, fmt.Errorf("opcda: activate OPCEnum: %w", hresult.FromCode(uint32(result.HResult)))
	}
	if result.OXIDBindings == nil || result.RemoteUnknown == nil || len(result.InterfaceData) == 0 || result.InterfaceData[0] == nil || result.InterfaceData[0].IPID() == nil {
		return nil, fmt.Errorf("opcda: OPCEnum activation returned incomplete object information")
	}
	conn, err := dcerpc.Dial(ctx, target.Address(), append(opts, tcpEndpointOptions(result.OXIDBindings, target.Address())...)...)
	if err != nil {
		return nil, fmt.Errorf("opcda: dial OPCEnum object: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	serverList, err := iopcserverlist.NewServerListClient(ctx, conn, auth)
	if err != nil {
		return nil, fmt.Errorf("opcda: OPCEnum client: %w", err)
	}
	this := &dcom.ORPCThis{Version: server.COMVersion}
	list := serverList.IPID(ctx, result.InterfaceData[0].IPID())
	servers := make(map[string]ServerInfo)
	var firstErr error
	for _, category := range []string{catidOPCDAServer20, catidOPCDAServer10, catidOPCDAServerBase} {
		catID, err := uuid.Parse(category)
		if err != nil {
			continue
		}
		cat := (*comcat.CategoryID)(dtyp.GUIDFromUUID(catID))
		res, err := list.EnumClassesOfCategories(ctx, &iopcserverlist.EnumClassesOfCategoriesRequest{
			This: this, ImplementedCount: 1, CategoryIDsImplemented: []*comcat.CategoryID{cat},
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if res.Return != 0 {
			if firstErr == nil {
				firstErr = fmt.Errorf("opcda: enum OPC DA servers: %s", hresult.FromCode(uint32(res.Return)))
			}
			continue
		}
		if res.ClassID == nil || res.ClassID.InterfacePointer() == nil || res.ClassID.InterfacePointer().IPID() == nil {
			continue
		}
		guids, err := enumServerGUIDs(ctx, conn, auth, this, res.ClassID.InterfacePointer().IPID())
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, g := range guids {
			if g == nil {
				continue
			}
			rawCLSID := g.UUID().String()
			clsid := strings.ToUpper(rawCLSID)
			if _, exists := servers[clsid]; exists {
				continue
			}
			info := ServerInfo{CLSID: clsid}
			if details, err := list.GetClassDetails(ctx, &iopcserverlist.GetClassDetailsRequest{
				This: this, ClassID: (*dcom.ClassID)(g),
			}); err == nil && details != nil && details.Return == 0 {
				info.ProgID, info.UserType = details.ProgrammaticID, details.UserType
			}
			servers[clsid] = info
		}
	}
	if len(servers) == 0 && firstErr != nil {
		return nil, fmt.Errorf("opcda: list OPC DA servers: %w", firstErr)
	}
	out := make([]ServerInfo, 0, len(servers))
	for _, info := range servers {
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ProgID != out[j].ProgID {
			return out[i].ProgID < out[j].ProgID
		}
		return out[i].CLSID < out[j].CLSID
	})
	return out, nil
}

func enumServerGUIDs(ctx context.Context, conn dcerpc.Conn, auth dcerpc.Option, this *dcom.ORPCThis, ipid *dcom.IPID) ([]*dtyp.GUID, error) {
	enum, err := ienumguid.NewIEnumGUIDClient(ctx, conn, auth)
	if err != nil {
		return nil, err
	}
	enum = enum.IPID(ctx, ipid)
	const batch = 64
	var out []*dtyp.GUID
	for {
		next, err := enum.Next(ctx, &ienumguid.NextRequest{This: this, Count: batch})
		if err != nil && !errors.Is(err, hresult.ErrorArithmeticOverflow) {
			return nil, err
		}
		if next == nil {
			break
		}
		out = append(out, next.Elements...)
		if next.Fetched < batch {
			break
		}
	}
	return out, nil
}
