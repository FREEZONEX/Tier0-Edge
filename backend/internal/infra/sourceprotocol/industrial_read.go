package sourceprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"

	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread"
	"backend/internal/industrialread/ethercat"
	"backend/internal/industrialread/wire"
)

type industrialHandler struct{ protocol sourcestream.Protocol }

func IndustrialReadHandlers() []FieldbusHandler {
	var handlers []FieldbusHandler
	for _, p := range sourcestream.IndustrialReadProtocols() {
		if p == sourcestream.SNMP || p == sourcestream.S7 || p == sourcestream.KNXnet {
			continue
		}
		if p == sourcestream.IOLink || p == sourcestream.KeyenceIV2 || p.PassiveMonitor() {
			handlers = append(handlers, sensorHandler{industrialHandler{p}})
			continue
		}
		if p == sourcestream.ADS {
			handlers = append(handlers, &adsHandler{industrialHandler: industrialHandler{p}})
			continue
		}
		handlers = append(handlers, industrialHandler{p})
	}
	return handlers
}
func (h industrialHandler) Protocol() sourcestream.Protocol { return h.protocol }
func (industrialHandler) Release(int64)                     {}
func (industrialHandler) Close()                            {}
func (h industrialHandler) reader(r wireRequest) (industrialread.Source, error) {
	src, err := industrialread.New(string(h.protocol), r.Definition.Endpoint, r.Definition.Industrial)
	if err == nil && h.protocol == sourcestream.EtherCAT && r.Definition.WatchIndustrial != nil {
		return src.WithSDOs(*r.Definition.WatchIndustrial)
	}
	return src, err
}
func (h industrialHandler) Probe(ctx context.Context, r wireRequest) error {
	src, err := h.reader(r)
	if err != nil {
		return industrialProbeError("SOURCE_CONFIG_INVALID", err)
	}
	if h.protocol == sourcestream.EtherCAT {
		err = ethercat.Probe(ctx, r.Definition.Endpoint)
	} else if len(src.Points()) > 0 {
		_, err = h.read(ctx, r, src, string(h.protocol)+":"+src.Points()[0].ID)
	} else {
		return industrialProbeError("SOURCE_CONFIG_INVALID", errors.New("missing points"))
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, ethercat.ErrUnavailable) {
		return industrialProbeError("SOURCE_ETHERCAT_UNAVAILABLE", err)
	}
	return industrialProbeError("SOURCE_POINT_READ_FAILED", err)
}

// Preserve the original cause for transport classification before the adapter
// serializes it. Only the stable code and public message cross that boundary.
func industrialProbeError(code string, cause error) error {
	return sourcestream.WithNativeError(cause, &sourcestream.NativeErrorDetail{Code: code, Message: fieldbusProbeReasons[code].message})
}
func (h industrialHandler) Discover(_ context.Context, r wireRequest) ([]sourcestream.NativeResource, error) {
	src, err := h.reader(r)
	if err != nil {
		return nil, err
	}
	points := src.Points()
	out := make([]sourcestream.NativeResource, 0, len(points))
	for _, p := range points {
		models := []sourcestream.AccessModel{sourcestream.Publish}
		if p.Writable {
			models = append(models, sourcestream.Subscribe)
		}
		out = append(out, sourcestream.NativeResource{ID: string(h.protocol) + ":" + p.ID, Name: p.ID, Models: models, Metadata: map[string]any{"address": p.Address, "count": p.Count, "readOnly": !p.Writable, "writable": p.Writable, "writeType": p.WriteType, "origin": "configured"}})
	}
	return out, nil
}
func (h industrialHandler) Invoke(ctx context.Context, r wireRequest, ref string, input any) (any, error) {
	src, err := h.reader(r)
	if err != nil {
		return nil, err
	}
	var value json.RawMessage
	if input != nil {
		args, ok := input.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid point operation")
		}
		switch args["operation"] {
		case "write":
			v, exists := args["value"]
			if !exists || len(args) != 2 || !src.CanWrite(ref) {
				return nil, fmt.Errorf("point write unavailable")
			}
			value, err = json.Marshal(v)
			if err != nil {
				return nil, err
			}
		case "read":
			if len(args) != 1 {
				return nil, fmt.Errorf("invalid point read")
			}
		default:
			return nil, fmt.Errorf("unsupported point operation")
		}
	}
	result, err := h.transfer(ctx, r, src, ref, value)
	if errors.Is(err, wire.ErrWriteUnconfirmed) {
		return nil, wireFailure(wireResultUnknown, err)
	}
	return result, err
}
func (h industrialHandler) read(ctx context.Context, r wireRequest, source industrialread.Source, ref string) (any, error) {
	return h.transfer(ctx, r, source, ref, nil)
}
func (h industrialHandler) transfer(ctx context.Context, r wireRequest, source industrialread.Source, ref string, value json.RawMessage) (any, error) {
	if !source.HasResource(ref) {
		return nil, fmt.Errorf("undeclared %s point", h.protocol)
	}
	if source.RequiresSNMPCredentials() {
		if !sourcestream.ValidSNMPCredential(r.Credential) {
			return nil, wireFailure(wireCredentialInvalid, nil)
		}
		var err error
		source, err = source.WithSNMPCredentials(sourcestream.SNMPWireCredentials(r.Credential))
		if err != nil {
			return nil, wireFailure(wireCredentialInvalid, nil)
		}
	}
	u, err := url.Parse(r.Definition.Endpoint)
	if err != nil {
		return nil, err
	}
	if u.Scheme == "serial" || u.Scheme == "ethercat" {
		if value != nil {
			return source.WriteLocal(ctx, ref, value)
		}
		return source.ReadLocal(ctx, ref)
	}
	address, err := resolveIndustrialEndpoint(ctx, u)
	if err != nil {
		return nil, err
	}
	if value != nil {
		return source.WriteAt(ctx, address, ref, value)
	}
	return source.ReadAt(ctx, address, ref)
}

func (h industrialHandler) connect(ctx context.Context, r wireRequest) (industrialread.Source, string, error) {
	src, err := h.reader(r)
	if err != nil {
		return industrialread.Source{}, "", err
	}
	if h.protocol.PassiveMonitor() {
		return src, "", nil
	}
	u, err := url.Parse(r.Definition.Endpoint)
	if err != nil {
		return industrialread.Source{}, "", err
	}
	address, err := resolveIndustrialEndpoint(ctx, u)
	return src, address, err
}

func resolveIndustrialEndpoint(ctx context.Context, u *url.URL) (string, error) {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, u.Hostname())
	if err != nil {
		return "", err
	}
	if len(ips) == 0 {
		return "", fmt.Errorf("device hostname has no address")
	}
	return net.JoinHostPort(ips[0].IP.String(), u.Port()), nil
}

func (h industrialHandler) watchResources(r wireRequest) ([]sourcestream.NativeResource, error) {
	if err := r.Definition.WatchIndustrial.Validate(string(h.protocol)); err != nil {
		return nil, err
	}
	out := make([]sourcestream.NativeResource, 0, len(r.Definition.WatchIndustrial.Points))
	for _, p := range r.Definition.WatchIndustrial.Points {
		out = append(out, sourcestream.NativeResource{ID: string(h.protocol) + ":" + p.ID, Name: p.ID, Models: []sourcestream.AccessModel{sourcestream.Publish}})
	}
	return out, nil
}
