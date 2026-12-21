package sourceprotocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/zeromicro/go-zero/core/logx"
)

// OPC UA runs in the managed Node process, reachable only via a private socket.
// It receives a single Source's configuration, never a database or Docker client.
type OPCUADriver struct {
	http    *http.Client
	points  *http.Client
	sources sync.Map
}

func NewOPCUA(socket string) *OPCUADriver {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialOPCUA(ctx, socket)
		},
		MaxConnsPerHost: 128, IdleConnTimeout: 10 * time.Second,
	}
	// Manual point queries never take a socket slot from a long-lived watch.
	points := transport.Clone()
	points.MaxConnsPerHost = 4
	return &OPCUADriver{http: &http.Client{Transport: transport}, points: &http.Client{Transport: points}}
}

type discoveryIDKey struct{}

func (d *OPCUADriver) discoveryReader(watchID string) sourcestream.DiscoveryPointReader {
	return func(ctx context.Context, page, size int, search string) (sourcestream.DiscoveryPointPage, error) {
		var result sourcestream.DiscoveryPointPage
		q := url.Values{"watchId": {watchID}, "page": {strconv.Itoa(page)}, "size": {strconv.Itoa(size)}, "search": {search}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://source-runtime/opcua/watch/points?"+q.Encode(), nil)
		if err != nil {
			return result, ErrProtocol
		}
		resp, err := d.points.Do(req)
		if err != nil {
			return result, sourcestream.ErrUnavailable
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return result, nil
		}
		if resp.StatusCode != http.StatusOK {
			return result, sourcestream.ErrUnavailable
		}
		if json.NewDecoder(io.LimitReader(resp.Body, streamexec.MaxExchangeBytes)).Decode(&result) != nil ||
			result.List == nil || len(result.List) > size || result.Total < len(result.List) {
			return result, ErrProtocol
		}
		result.Available = true
		return result, nil
	}
}

func (d *OPCUADriver) Ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://source-runtime/opcua/readyz", nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnavailable, err), sourcestream.NativeErrorInfo(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sourcestream.ErrUnavailable
	}
	return nil
}

// 冷启动只等待私有运行时就绪；不重试已经派发的协议操作。
func (d *OPCUADriver) prepareRead(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for bounded.Err() == nil {
		if d.Ready(bounded) == nil {
			return bounded.Err()
		}
		select {
		case <-bounded.Done():
		case <-ticker.C:
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return context.Canceled
	}
	// Only the private adapter was contacted during the readiness window.
	return sourcestream.ErrUnavailable
}

type opcuaError struct {
	Error      string                          `json:"error"`
	Diagnostic *sourcestream.NativeErrorDetail `json:"diagnostic,omitempty"`
}

type opcuaRequest struct {
	PollOnce             bool              `json:"pollOnce,omitempty"`
	IncludeReadBatches   bool              `json:"includeReadBatches,omitempty"`
	Method               string            `json:"method,omitempty"`
	NamespaceURIs        map[string]string `json:"namespaceUris,omitempty"`
	NamespaceIndexPinned bool              `json:"namespaceIndexPinned,omitempty"`

	PointSchema    bool                             `json:"pointSchema,omitempty"`
	SelectionOnly  bool                             `json:"selectionOnly,omitempty"`
	ResourceRefs   []string                         `json:"resourceRefs,omitempty"`
	PointIdentity  bool                             `json:"pointIdentity,omitempty"`
	FreshSession   bool                             `json:"freshSession,omitempty"`
	Discovery      *sourcestream.OPCUADiscoveryRule `json:"discovery,omitempty"`
	SourceID       int64                            `json:"sourceId"`
	ConfigRevision int64                            `json:"configRevision,omitempty"`
	Definition     sourcestream.SourceDefinition    `json:"definition"`
	Credential     sourcestream.Credential          `json:"credential"`
	Parent         string                           `json:"parent,omitempty"`
	ResourceRef    string                           `json:"resourceRef,omitempty"`
	Input          any                              `json:"input,omitempty"`
}

func opcuaInput(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential) opcuaRequest {
	revision := connectionConfigRevision(ctx)
	return opcuaRequest{SourceID: id, ConfigRevision: revision, Definition: def, Credential: credential}
}

func (d *OPCUADriver) ReleaseSource(id int64) {
	d.sources.Delete(id)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.call(ctx, "/release", struct {
		SourceID int64 `json:"sourceId"`
	}{id}, nil); err != nil {
		logx.Errorf("Source %d OPC UA client connection cleanup failed: %v", id, err)
	}
}

func (d *OPCUADriver) Close() {
	d.sources.Range(func(key, value any) bool { d.ReleaseSource(key.(int64)); return true })
	d.http.CloseIdleConnections()
	if d.points != nil {
		d.points.CloseIdleConnections()
	}
}

func (d *OPCUADriver) request(ctx context.Context, path string, input any) (*http.Response, error) {
	if body, ok := input.(opcuaRequest); ok && path != "/certificates/probe" && body.SourceID > 0 && body.Definition.ConnectionRole() == sourcestream.ClientRole {
		d.sources.Store(body.SourceID, struct{}{})
	}
	maxRequestBytes := 1024 * 1024
	// A pinned client Source carries its allowlist on every operation. The
	// adapter separately bounds invoke input and validates the selected node.
	body, hasDefinition := input.(opcuaRequest)
	if path == "/watch" || path == "/discover" || hasDefinition && body.Definition.ConnectionRole() == sourcestream.ClientRole && body.Definition.OPCUA != nil && len(body.Definition.OPCUA.NodeIDs) > 0 &&
		(path == "/probe" || path == "/certificates/probe" || path == "/invoke") {
		maxRequestBytes = streamexec.MaxExchangeBytes
	}
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > maxRequestBytes {
		return nil, ErrProtocol
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://source-runtime/opcua"+path, bytes.NewReader(raw))
	if err != nil {
		return nil, ErrProtocol
	}
	req.Header.Set("Content-Type", "application/json")
	if path == "/watch" {
		if watchID, _ := ctx.Value(discoveryIDKey{}).(string); watchID != "" {
			req.Header.Set("X-Tier0-Discovery-Watch", watchID)
		}
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnavailable, err), sourcestream.NativeErrorInfo(err))
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, sourcestream.ErrUnavailable
	}
	return resp, nil
}

func (d *OPCUADriver) call(ctx context.Context, path string, input any, output any) error {
	timeout, limit := 30*time.Second, 1024*1024
	if path == "/discover" {
		limit = streamexec.MaxExchangeBytes
	}
	if path == "/structure" {
		timeout, limit = sourcestream.StructureScanTimeout, sourcestream.MaxStructureSnapshotBytes
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := d.request(ctx, path, input)
	if err != nil {
		if path == "/invoke" {
			return sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnknownResult, err), sourcestream.NativeErrorInfo(err))
		}
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil || len(raw) > limit {
		if path == "/invoke" {
			return sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnknownResult, err), sourcestream.NativeErrorInfo(err))
		}
		return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
	}
	var envelope struct {
		opcuaError
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
	}
	if envelope.Error != "" {
		return sourcestream.WithNativeError(opcuaWireError(envelope.Error), envelope.Diagnostic)
	}
	if output != nil {
		if err := json.Unmarshal(envelope.Data, output); err != nil {
			return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
		}
	}
	return nil
}

func opcuaWireError(code string) error {
	switch code {
	case "":
		return nil
	case "SourceStream.resultUnknown":
		return sourcestream.ErrUnknownResult
	case "SourceStream.credentialInvalid":
		return sourcestream.ErrCredential
	case "SourceStream.deviceConnectFailed":
		return sourcestream.ErrDeviceConnect
	case "SourceStream.opcuaClientCertificateUntrusted":
		return errors.Join(sourcestream.ErrDeviceConnect, sourcestream.ErrOPCUAClientCertificateUntrusted)
	case "SourceStream.deviceSessionFailed":
		return sourcestream.ErrDeviceSession
	case "SourceStream.opcuaFolderLimit":
		return &sourcestream.ValidationError{Field: "opcua.folder", Code: "previewLimit"}
	case "SourceStream.opcuaRuleLimit":
		return &sourcestream.ValidationError{Field: "acquisition.discovery", Code: "ruleLimit"}
	case "SourceStream.certificateReadFailed", "SourceStream.pointReadFailed":
		return sourcestream.ErrPreviewNodeRead
	case "SourceStream.opcuaSecurityUnsupported":
		return &sourcestream.ValidationError{Field: "opcua.securityMode", Code: "unsupportedCapability"}
	default:
		return ErrProtocol
	}
}

func (r *Runtime) OPCUAClientCertificate(ctx context.Context, id int64, pinnedPEM string) (string, error) {
	driver, ok := r.drivers[sourcestream.OPCUA].(*OPCUADriver)
	if !ok {
		return "", sourcestream.ErrUnavailable
	}
	input := struct {
		SourceID   int64                      `json:"sourceId"`
		Definition sourcestream.RuntimeSource `json:"definition"`
	}{id, sourcestream.RuntimeSource{OPCUA: &sourcestream.OPCUAOptions{ServerCertificate: pinnedPEM}}}
	var certificate string
	err := driver.call(ctx, "/certificates/client", input, &certificate)
	return certificate, err
}

// ProbeOPCUACertificate uses the private runtime's isolated, read-only
// probe path. It never releases or mutates a running Source connection.
func (r *Runtime) ProbeOPCUACertificate(ctx context.Context, id int64, definition sourcestream.RuntimeSource, credentials sourcestream.Credential) error {
	driver, ok := r.drivers[sourcestream.OPCUA].(*OPCUADriver)
	if !ok {
		return sourcestream.ErrUnavailable
	}
	var result struct {
		Verified bool `json:"verified"`
	}
	if err := driver.call(ctx, "/certificates/probe", opcuaInput(ctx, id, definition, credentials), &result); err != nil {
		return err
	}
	if !result.Verified {
		return sourcestream.ErrPreviewNodeRead
	}
	return nil
}

func (d *OPCUADriver) SyncServerSources(ctx context.Context, sources []sourcestream.ManagedServerSource) error {
	if sources == nil {
		sources = []sourcestream.ManagedServerSource{}
	}
	return d.call(ctx, "/managed/sync", struct {
		Sources []sourcestream.ManagedServerSource `json:"sources"`
	}{Sources: sources}, nil)
}

func (r *Runtime) SyncServerSources(ctx context.Context, sources []sourcestream.ManagedServerSource) error {
	driver, ok := r.serverDrivers[sourcestream.OPCUA].(interface {
		SyncServerSources(context.Context, []sourcestream.ManagedServerSource) error
	})
	if !ok {
		return sourcestream.ErrUnavailable
	}
	return driver.SyncServerSources(ctx, sources)
}

func (d *OPCUADriver) Probe(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential) error {
	if err := d.prepareRead(ctx); err != nil {
		return err
	}
	body := opcuaInput(ctx, id, def, credential)
	body.FreshSession = sourcestream.FreshSourceProbe(ctx)
	body.ResourceRef = sourcestream.FreshSourceProbePoint(ctx)
	if body.ResourceRef == "" {
		return d.call(ctx, "/probe", body, nil)
	}
	var result struct {
		Health             string `json:"health"`
		CheckedResourceRef string `json:"checkedResourceRef"`
	}
	if err := d.call(ctx, "/probe", body, &result); err != nil {
		return err
	}
	if result.Health != "healthy" || result.CheckedResourceRef != body.ResourceRef {
		return sourcestream.ErrPreviewNodeRead
	}
	return nil
}
func (d *OPCUADriver) Discover(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential, parent string) ([]sourcestream.NativeResource, error) {
	var result []sourcestream.NativeResource
	body := opcuaInput(ctx, id, def, credential)
	body.Parent, body.ResourceRefs = parent, def.DiscoverResourceRefs
	body.SelectionOnly = def.DiscoverSelection
	err := d.call(ctx, "/discover", body, &result)
	return result, err
}
func (d *OPCUADriver) Invoke(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential, resource string, input any) (any, error) {
	var operation struct {
		Operation string `json:"operation"`
	}
	raw, err := json.Marshal(input)
	if err != nil || json.Unmarshal(raw, &operation) != nil {
		return nil, ErrProtocol
	}
	if operation.Operation == "read" {
		if err := d.prepareRead(ctx); err != nil {
			return nil, err
		}
	}
	var result any
	body := opcuaInput(ctx, id, def, credential)
	body.ResourceRef, body.Input = resource, input
	err = d.call(ctx, "/invoke", body, &result)
	return result, err
}
func (d *OPCUADriver) Watch(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, emit func(Input) error) (watchErr error) {
	once := def.WatchOnce
	defer sourcestream.ReportWatchReady(ctx, false)
	var downstreamFailed bool
	defer func() {
		if watchErr != nil && !downstreamFailed {
			sourcestream.ReportOPCUAWatchResult(ctx, watchErr)
		}
	}()
	body := opcuaInput(ctx, id, def, credential)
	body.PollOnce = once
	body.IncludeReadBatches = sourcestream.HasOPCUAWatchObserver(ctx)
	body.Method = def.WatchMethod
	body.NamespaceURIs, body.NamespaceIndexPinned = def.WatchNamespaceURIs, def.WatchNamespacePinned
	body.Discovery, body.PointIdentity, body.PointSchema = def.WatchDiscovery, def.WatchPointIdentity, def.WatchPointSchema
	resp, err := d.request(ctx, "/watch", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	contentType := resp.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "application/json") {
		// Before the first watch event the worker returns the normal error envelope.
		var rejection opcuaError
		if json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&rejection) == nil && rejection.Error != "" {
			return sourcestream.WithNativeError(opcuaWireError(rejection.Error), rejection.Diagnostic)
		}
	}
	if !strings.HasPrefix(contentType, "application/x-ndjson") {
		return ErrProtocol
	}
	// Only the managed runtime can confirm MonitoredItem initialization (or
	// installation of a Server watch). Legacy HTTP 200 alone is not readiness.
	if once && resp.Header.Get("X-Tier0-Poll-Once") != "1" {
		return sourcestream.ErrUnavailable
	}
	if resp.Header.Get("X-Tier0-Watch-Ready") == "1" {
		sourcestream.ReportWatchReady(ctx, true)
		sourcestream.ReportOPCUAWatchResult(ctx, nil)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 4*1024*1024)
	batched := resp.Header.Get("X-Tier0-Watch-Batch") != ""
	for scanner.Scan() {
		line := scanner.Bytes()
		if batched && len(line) > 0 && line[0] == '[' {
			var events []watchEvent
			if err := json.Unmarshal(line, &events); err != nil {
				return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
			}
			for _, event := range events {
				if err := consumeWatchEvent(ctx, event, once, emit, &downstreamFailed); err != nil {
					if errors.Is(err, errWatchRoundComplete) {
						return nil
					}
					return err
				}
			}
			continue
		}
		var event watchEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
		}
		if err := consumeWatchEvent(ctx, event, once, emit, &downstreamFailed); err != nil {
			if errors.Is(err, errWatchRoundComplete) {
				return nil
			}
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sourcestream.WithNativeError(errors.Join(ErrProtocol, scanner.Err()), sourcestream.NativeErrorInfo(scanner.Err()))
}

type watchEvent struct {
	Input
	opcuaError
	RoundComplete bool                         `json:"roundComplete"`
	ReadBatch     *sourcestream.OPCUAReadBatch `json:"readBatch"`
}

func consumeWatchEvent(ctx context.Context, event watchEvent, once bool, emit func(Input) error, downstreamFailed *bool) error {
	if event.Error != "" {
		return sourcestream.WithNativeError(opcuaWireError(event.Error), event.Diagnostic)
	}
	if once && event.RoundComplete {
		return errWatchRoundComplete
	}
	if event.ReadBatch != nil {
		sourcestream.ReportOPCUAReadBatch(ctx, *event.ReadBatch)
		return nil
	}
	if event.ResourceRef == "" {
		return ErrProtocol
	}
	if err := emit(event.Input); err != nil {
		*downstreamFailed = true
		return err
	}
	return nil
}

var errWatchRoundComplete = errors.New("opcua watch round complete")

func (d *OPCUADriver) ScanStructure(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential) ([]sourcestream.StructureTag, error) {
	body := opcuaInput(ctx, id, def, credential)
	body.Discovery, body.PointSchema = def.WatchDiscovery, def.WatchPointSchema
	body.NamespaceURIs, body.NamespaceIndexPinned = def.WatchNamespaceURIs, def.WatchNamespacePinned
	var tags []sourcestream.StructureTag
	err := d.call(ctx, "/structure", body, &tags)
	if err == nil && tags == nil {
		return nil, ErrProtocol
	}
	return tags, err
}

func (r *Runtime) ScanStructure(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential) ([]sourcestream.StructureTag, error) {
	driver, ok := r.drivers[def.Protocol].(sourcestream.StructureScanner)
	if !ok || r.isClosed() || def.ConnectionRole() != sourcestream.ClientRole {
		return nil, sourcestream.ErrUnavailable
	}
	return driver.ScanStructure(ctx, id, def, credential)
}
