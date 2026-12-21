package sourceprotocol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"
	"backend/internal/industrialread"
	"backend/internal/industrialread/ads"
	"backend/internal/infra/localipc"
	"backend/internal/infra/sourceprotocol/opcdaruntime"
)

// The fieldbus adapters (S7, KNXnet/IP, BACnet/IP) share one wire contract, so
// adding a protocol costs one handler implementation and no deployment unit of
// its own: every adapter lives in the one source-runtime process.

const (
	// wireLimit bounds one request and one response body.
	wireLimit = 1 << 20

	// wireOperationTimeout bounds one short operation.
	wireOperationTimeout = 30 * time.Second

	// wireDefaultPollMs is the watch interval when a Source declares none.
	wireDefaultPollMs = 1000
)

// Wire error codes shared by every fieldbus adapter.
const (
	wirePointRejected     = "SourceStream.pointRejected"
	wireProtocolFailed    = "SourceStream.protocolFailed"
	wireUnavailable       = "SourceStream.unavailable"
	wireCredentialInvalid = "SourceStream.credentialInvalid"
	wireResultUnknown     = "SourceStream.resultUnknown"
)

// wireRequest is the body a fieldbus adapter receives over the private socket.
type wireRequest struct {
	Acquisition *industrialread.Acquisition   `json:"acquisition,omitempty"`
	PollOnce    bool                          `json:"pollOnce,omitempty"`
	SourceID    int64                         `json:"sourceId"`
	Revision    int64                         `json:"revision,omitempty"`
	Definition  sourcestream.SourceDefinition `json:"definition"`
	Credential  sourcestream.Credential       `json:"credential"`
	Parent      string                        `json:"parent,omitempty"`
	ResourceRef string                        `json:"resourceRef,omitempty"`
	Input       any                           `json:"input,omitempty"`
}

// wireResponse is the single JSON answer of a fieldbus adapter.
type wireResponse struct {
	Data       json.RawMessage                 `json:"data,omitempty"`
	Error      string                          `json:"error,omitempty"`
	Diagnostic *sourcestream.NativeErrorDetail `json:"diagnostic,omitempty"`
}

// wireError is a failure carrying a stable wire code.
type wireError struct {
	code string
	err  error
}

func (e *wireError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return e.code
}

func (e *wireError) Unwrap() error { return e.err }

// wireFailure builds a coded failure; a nil cause keeps the code only.
func wireFailure(code string, cause error) error { return &wireError{code: code, err: cause} }

// wireCodeOf reports the stable code for err; an unclassified failure is a
// protocol failure and a cancelled context is unavailability.
func wireCodeOf(err error) string {
	var coded *wireError
	if errors.As(err, &coded) {
		return coded.code
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return wireUnavailable
	}
	return wireProtocolFailed
}

// Adapter and backend share fixed public explanations. Driver strings are not
// suitable for the persisted Source health message.
var fieldbusProbeReasons = map[string]struct{ stage, message string }{
	"SOURCE_MONITOR_UNAVAILABLE":  {"runtime", "Check the authorized Linux mirror interface or receive-only DP adapter and its permissions."},
	"SOURCE_MONITOR_FRAME":        {"protocol", "No valid cyclic input received. Check the monitor, station filters and expected frame length."},
	"SOURCE_ETHERCAT_UNAVAILABLE": {"runtime", "EtherCAT requires the IgH ethercat command on the Linux collection node. Check the source-runtime installation and PATH."},
	"SOURCE_CONFIG_INVALID":       {"configuration", "Check the endpoint and point configuration for this protocol."},
	"SOURCE_DNS_FAILED":           {"dns", "The collection node could not resolve the device hostname. Check its DNS configuration."},
	"SOURCE_CONNECTION_REFUSED":   {"connect", "The device refused the connection. Check its address and listening port."},
	"SOURCE_NETWORK_UNREACHABLE":  {"connect", "The device is unreachable. Check the network route from the collection node."},
	"SOURCE_CONNECTION_RESET":     {"connect", "The connection was reset. Check the device listener and network path."},
	"SOURCE_TIMEOUT":              {"protocol", "The device check timed out. Check connectivity and device response time."},
	"SOURCE_TLS_FAILED":           {"tls", "The TLS handshake failed. Check the device certificate and trust configuration."},
	"SOURCE_CHECK_CANCELLED":      {"protocol", "The device check was cancelled."},
	"SOURCE_POINT_READ_FAILED":    {"pointRead", "The first configured point could not be read. Check the device connection, protocol settings and point address."},
}

func fieldbusProbeDiagnostic(err error, native *sourcestream.NativeErrorDetail) *sourcestream.NativeErrorDetail {
	// Keep the dedicated SNMPv3 diagnostics consumed by CheckSource.
	if native != nil && (native.Code == "SNMPTimeout" || native.Code == "SNMPNoSuchObject") {
		return native
	}
	code := sourcehealth.New(sourcehealth.Connection, "protocol", time.Now(), err).ErrorCode
	switch {
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		code = "SOURCE_NETWORK_UNREACHABLE"
	case errors.Is(err, syscall.ECONNRESET):
		code = "SOURCE_CONNECTION_RESET"
	}
	if reason, ok := fieldbusProbeReasons[code]; ok {
		return &sourcestream.NativeErrorDetail{Code: code, Message: reason.message}
	}
	return native
}

// FieldbusHandler is the protocol half of one adapter. The runtime half owns the
// socket, routing, bounds, error envelope and watch stream.
type FieldbusHandler interface {
	// Protocol is the Source protocol this handler serves.
	Protocol() sourcestream.Protocol
	// Probe checks the device connection without writing anything.
	Probe(ctx context.Context, request wireRequest) error
	// Discover reports the declared points as native resources.
	Discover(ctx context.Context, request wireRequest) ([]sourcestream.NativeResource, error)
	// Invoke reads or writes one point.
	Invoke(ctx context.Context, request wireRequest, reference string, input any) (any, error)
	// Release drops any cached connection of one Source.
	Release(sourceID int64)
	// Close releases every connection.
	Close()
}

// FieldbusRuntime serves one handler on the private socket.
type FieldbusRuntime struct {
	handler FieldbusHandler
	closed  atomic.Bool
}

func NewFieldbusRuntime(handler FieldbusHandler) *FieldbusRuntime {
	return &FieldbusRuntime{handler: handler}
}

// Close releases the handler's connections; the socket owner calls it once.
func (r *FieldbusRuntime) Close() {
	if r.closed.CompareAndSwap(false, true) {
		r.handler.Close()
	}
}

func (r *FieldbusRuntime) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if request.Method == http.MethodGet && request.URL.Path == "/readyz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if request.Method != http.MethodPost {
		writeWire(w, http.StatusNotFound, wireResponse{Error: wireProtocolFailed})
		return
	}
	switch request.URL.Path {
	case "/probe", "/discover", "/invoke", "/release", "/watch", "/servers":
	default:
		writeWire(w, http.StatusNotFound, wireResponse{Error: wireProtocolFailed})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, wireLimit+1))
	if err != nil || len(raw) > wireLimit {
		writeWire(w, http.StatusOK, wireResponse{Error: wireProtocolFailed})
		return
	}
	var body wireRequest
	if err := json.Unmarshal(raw, &body); err != nil || body.SourceID < 1 {
		writeWire(w, http.StatusOK, wireResponse{Error: wireProtocolFailed})
		return
	}
	if body.Definition.Protocol != r.handler.Protocol() {
		writeWire(w, http.StatusOK, wireResponse{Error: wireProtocolFailed})
		return
	}
	if request.URL.Path == "/watch" {
		if body.Definition.Protocol.UsesIndustrialAcquisition() {
			body.Definition.WatchIndustrial = body.Acquisition
		}
		// A watch owns the response for its whole life and streams itself.
		if err := r.serveWatch(request.Context(), w, body); err != nil {
			return
		}
		return
	}
	// A fieldbus handler owns one device connection per Source; a stalled
	// operation must not hold the socket open forever.
	ctx, cancel := context.WithTimeout(request.Context(), wireOperationTimeout)
	defer cancel()
	data, failure := r.dispatch(ctx, request.URL.Path, body)
	if failure != nil {
		diagnostic := sourcestream.NativeErrorInfo(failure)
		if request.URL.Path == "/probe" {
			diagnostic = fieldbusProbeDiagnostic(failure, diagnostic)
		}
		writeWire(w, http.StatusOK, wireResponse{Error: wireCodeOf(failure), Diagnostic: diagnostic})
		return
	}
	encoded, err := marshalNoEscape(data)
	if err != nil {
		writeWire(w, http.StatusOK, wireResponse{Error: wireProtocolFailed})
		return
	}
	writeWire(w, http.StatusOK, wireResponse{Data: encoded})
}

// dispatch runs one short operation.
func (r *FieldbusRuntime) dispatch(ctx context.Context, path string, body wireRequest) (any, error) {
	switch path {
	case "/release":
		r.handler.Release(body.SourceID)
		return map[string]bool{"released": true}, nil
	case "/probe":
		if err := r.handler.Probe(ctx, body); err != nil {
			return nil, err
		}
		return map[string]any{"health": "healthy"}, nil
	case "/servers":
		enumerator, ok := r.handler.(interface {
			Servers(context.Context, wireRequest) ([]opcdaruntime.ServerInfo, error)
		})
		if !ok {
			return nil, wireFailure(wireProtocolFailed, errors.New("fieldbus server enumeration is unavailable"))
		}
		return enumerator.Servers(ctx, body)
	case "/discover":
		resources, err := r.handler.Discover(ctx, body)
		if err != nil {
			return nil, err
		}
		if resources == nil {
			resources = []sourcestream.NativeResource{}
		}
		return resources, nil
	default:
		return r.handler.Invoke(ctx, body, body.ResourceRef, body.Input)
	}
}

// serveWatch streams point values as ndjson until the client disconnects.
func (r *FieldbusRuntime) serveWatch(ctx context.Context, w http.ResponseWriter, body wireRequest) error {
	// An initial read can fail before readiness. Acknowledge the poll
	// contract on errors too so the client can use the device diagnostic.
	if body.PollOnce {
		w.Header().Set("X-Tier0-Poll-Once", "1")
	}
	resources, err := r.handler.Discover(ctx, body)
	if err != nil {
		writeWire(w, http.StatusOK, wireResponse{Error: wireCodeOf(err), Diagnostic: sourcestream.NativeErrorInfo(err)})
		return err
	}
	if len(resources) == 0 {
		writeWire(w, http.StatusOK, wireResponse{Error: wireProtocolFailed})
		return ErrProtocol
	}
	batch, batched := r.handler.(interface {
		poll(context.Context, wireRequest, []sourcestream.NativeResource) (map[string]any, error)
	})
	poll := func() (map[string]any, error) {
		operationCtx, cancel := context.WithTimeout(ctx, wireOperationTimeout)
		defer cancel()
		return batch.poll(operationCtx, body, resources)
	}
	if h, ok := r.handler.(*s7Handler); ok && len(body.Definition.Industrial) == 0 && len(resources) > 1 {
		batched = true
		poll = h.watchPoll(ctx, body)
	}
	var subscription *ads.Subscription
	if h, ok := r.handler.(*adsHandler); ok {
		if body.Definition.WatchIndustrial == nil {
			return ErrProtocol
		}
		session, release, e := h.acquire(ctx, body)
		if e != nil {
			writeWire(w, http.StatusOK, wireResponse{Error: wireCodeOf(e), Diagnostic: sourcestream.NativeErrorInfo(e)})
			return e
		}
		defer release()
		a := body.Definition.WatchIndustrial
		if a.Method == "subscribe" && !body.PollOnce {
			subscription, err = session.Subscribe(ctx, a.Points, a.PollIntervalMs)
			if err != nil {
				writeWire(w, http.StatusOK, wireResponse{Error: wireCodeOf(err), Diagnostic: sourcestream.NativeErrorInfo(err)})
				return err
			}
			defer subscription.Close()
			batched = false
		} else {
			batched = true
			poll = func() (map[string]any, error) { return session.Poll(ctx, a.Points) }
		}
	}
	var polled map[string]any
	if batched {
		polled, err = poll()
		if err != nil {
			writeWire(w, http.StatusOK, wireResponse{Error: wireCodeOf(err), Diagnostic: sourcestream.NativeErrorInfo(err)})
			return err
		}
	}
	// Readiness means the complete initial round succeeded. Non-batched drivers
	// read each resource through Invoke; reporting ready before those reads let a
	// disconnected device look healthy between every failed retry.
	type initialSample struct {
		id    string
		value any
	}
	var initial []initialSample
	if subscription == nil {
		for _, resource := range resources {
			if polled != nil {
				value, exists := polled[resource.ID]
				if !exists {
					continue
				}
				initial = append(initial, initialSample{id: resource.ID, value: value})
				continue
			}
			value, readErr := r.handler.Invoke(ctx, body, resource.ID, map[string]any{"operation": "read"})
			if readErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				writeWire(w, http.StatusOK, wireResponse{Error: wireCodeOf(readErr), Diagnostic: sourcestream.NativeErrorInfo(readErr)})
				return readErr
			}
			initial = append(initial, initialSample{id: resource.ID, value: value})
		}
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Tier0-Watch-Ready", "1")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	send := func(id string, value any, sampleTime int64) error {
		status, bad := value.(ads.Bad)
		if bad {
			value = nil
		}
		encoded, err := marshalNoEscape(value)
		if err != nil {
			return r.endWatch(w, ErrProtocol)
		}
		if err := encoder.Encode(fieldbusEvent{SampleTime: sampleTime, PointStatus: string(status), ResourceRef: id, Data: encoded, ReceivedAt: time.Now().UnixMilli()}); err != nil {
			return err
		}
		if subscription == nil && flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	for _, sample := range initial {
		if err := send(sample.id, sample.value, 0); err != nil {
			return err
		}
	}
	if body.PollOnce {
		_, err := io.WriteString(w, "{\"roundComplete\":true}\n")
		return err
	}
	for subscription != nil {
		events, err := subscription.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return r.endWatch(w, err)
		}
		for _, event := range events {
			if err := send("ads:"+event.ID, event.Value, event.SampleTime); err != nil {
				return err
			}
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	interval := time.Duration(FieldbusPollMs(fieldbusPollInterval(body.Definition))) * time.Millisecond
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		if batched {
			polled, err = poll()
			if err != nil {
				return r.endWatch(w, err)
			}
		}
		for _, resource := range resources {
			var value any
			var invokeErr error
			if polled != nil {
				var exists bool
				value, exists = polled[resource.ID]
				if !exists {
					continue
				}
			} else {
				value, invokeErr = r.handler.Invoke(ctx, body, resource.ID, map[string]any{"operation": "read"})
			}
			if invokeErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return r.endWatch(w, invokeErr)
			}
			if err := send(resource.ID, value, 0); err != nil {
				return err
			}
		}
	}
}

// endWatch reports a failure on an open stream as one final envelope line.
func (r *FieldbusRuntime) endWatch(w io.Writer, failure error) error {
	line, err := marshalNoEscape(wireResponse{Error: wireCodeOf(failure), Diagnostic: sourcestream.NativeErrorInfo(failure)})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "%s\n", line)
	return failure
}

// fieldbusEvent is one line of a fieldbus watch stream.
type fieldbusEvent struct {
	SampleTime  int64           `json:"sampleTime,omitempty"`
	PointStatus string          `json:"pointStatus,omitempty"`
	ResourceRef string          `json:"resourceRef"`
	Data        json.RawMessage `json:"data"`
	ReceivedAt  int64           `json:"receivedAt"`
}

// fieldbusPollInterval reads the declared poll interval of a fieldbus Source.
func fieldbusPollInterval(definition sourcestream.SourceDefinition) int {
	switch {
	case definition.OPCDA != nil:
		return definition.OPCDA.PollIntervalMs
	case definition.WatchIndustrial != nil:
		return definition.WatchIndustrial.PollIntervalMs
	case definition.S7 != nil:
		return definition.S7.PollIntervalMs
	case definition.KNX != nil:
		return definition.KNX.PollIntervalMs
	case definition.BACnet != nil:
		return definition.BACnet.PollIntervalMs
	case definition.SNMP != nil:
		return definition.SNMP.PollIntervalMs
	}
	return 0
}

// FieldbusPollMs bounds a declared poll interval, falling back to the default.
func FieldbusPollMs(interval int) int {
	if interval >= 100 && interval <= 3600000 {
		return interval
	}
	return wireDefaultPollMs
}

func writeWire(w http.ResponseWriter, status int, body wireResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// marshalNoEscape encodes without HTML escaping so device strings reach Backend
// unchanged.
func marshalNoEscape(value any) (json.RawMessage, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buffer.Bytes(), "\n"), nil
}

// RemoteFieldbus is the Backend-side driver of one fieldbus adapter.
type RemoteFieldbus struct {
	http     *http.Client
	protocol sourcestream.Protocol
	sources  sync.Map
}

func NewRemoteFieldbus(socket string, protocol sourcestream.Protocol) *RemoteFieldbus {
	return &RemoteFieldbus{
		protocol: protocol,
		http: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return localipc.Dial(ctx, socket)
			},
			MaxConnsPerHost: sourcePoolLimit + 32, IdleConnTimeout: time.Minute,
		}},
	}
}

// Ready reports whether this protocol's adapter answers on the socket.
func (d *RemoteFieldbus) Ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://source-runtime/"+string(d.protocol)+"/readyz", nil)
	if err != nil {
		return ErrProtocol
	}
	response, err := d.http.Do(request)
	if err != nil {
		return sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnavailable, err), sourcestream.NativeErrorInfo(err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return sourcestream.ErrUnavailable
	}
	return nil
}

// request posts one operation and unwraps the answer envelope.
func (d *RemoteFieldbus) request(ctx context.Context, body wireRequest, path string) (json.RawMessage, error) {
	raw, err := marshalNoEscape(body)
	if err != nil || len(raw) > wireLimit {
		return nil, ErrProtocol
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://source-runtime/"+string(d.protocol)+path, bytes.NewReader(raw))
	if err != nil {
		return nil, ErrProtocol
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := d.http.Do(request)
	if err != nil {
		cause := sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnavailable, err), sourcestream.NativeErrorInfo(err))
		var op *net.OpError
		if path == "/probe" && errors.As(err, &op) && op.Op == "dial" && ctx.Err() == nil {
			return nil, sourcehealth.Fail("runtime", "SOURCE_RUNTIME_UNAVAILABLE", "Could not reach the protocol adapter on the collection node. Check its service and retry.", cause)
		}
		return nil, cause
	}
	defer response.Body.Close()
	limited, err := io.ReadAll(io.LimitReader(response.Body, wireLimit+1))
	if err != nil || len(limited) > wireLimit || response.StatusCode != http.StatusOK {
		return nil, sourcestream.WithNativeError(ErrProtocol, sourcestream.NativeErrorInfo(err))
	}
	var envelope wireResponse
	if err := json.Unmarshal(limited, &envelope); err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
	}
	if envelope.Error != "" {
		err := wireDriverError(envelope.Error, envelope.Diagnostic)
		if path == "/probe" && envelope.Diagnostic != nil {
			code := envelope.Diagnostic.Code
			if reason, ok := fieldbusProbeReasons[code]; ok {
				message := reason.message
				if code == "SOURCE_POINT_READ_FAILED" && envelope.Diagnostic.Message != "" {
					message = envelope.Diagnostic.Message
				}
				return nil, sourcehealth.Fail(reason.stage, code, message, err)
			}
		}
		return nil, err
	}
	return envelope.Data, nil
}

// wireDriverError maps an adapter code onto the execution error Backend uses.
func wireDriverError(code string, diagnostic *sourcestream.NativeErrorDetail) error {
	var base error
	switch code {
	case wirePointRejected:
		base = errors.Join(ErrProtocol, sourcestream.ErrSourcePointRejected)
	case wireUnavailable:
		base = sourcestream.ErrUnavailable
	case wireCredentialInvalid:
		base = sourcestream.ErrCredential
	case wireResultUnknown:
		base = sourcestream.ErrUnknownResult
	default:
		base = ErrProtocol
	}
	if diagnostic == nil {
		return base
	}
	return sourcestream.WithNativeError(base, diagnostic)
}

func (d *RemoteFieldbus) Probe(ctx context.Context, id int64, definition sourcestream.RuntimeSource, credential sourcestream.Credential) error {
	d.sources.Store(id, struct{}{})
	_, err := d.request(ctx, wireRequest{SourceID: id, Definition: definition, Credential: credential}, "/probe")
	return err
}

func (d *RemoteFieldbus) Discover(ctx context.Context, id int64, definition sourcestream.RuntimeSource, credential sourcestream.Credential, parent string) ([]sourcestream.NativeResource, error) {
	data, err := d.request(ctx, wireRequest{SourceID: id, Definition: definition, Credential: credential, Parent: parent}, "/discover")
	if err != nil {
		return nil, err
	}
	var resources []sourcestream.NativeResource
	if err := json.Unmarshal(data, &resources); err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
	}
	return resources, nil
}

func (d *RemoteFieldbus) OPCDAServers(ctx context.Context, endpoint, username, secret string, timeout time.Duration) ([]sourcestream.OPCDAServer, error) {
	timeoutMs := int(timeout / time.Millisecond)
	if timeoutMs <= 0 {
		timeoutMs = 5000
	}
	definition := sourcestream.SourceDefinition{
		Name: "OPCEnum", Protocol: sourcestream.OPCDA, Endpoint: endpoint, RuntimeLocation: "local",
		FieldbusTimeoutMs: timeoutMs,
		OPCDA:             &sourcestream.OPCDAOptions{CLSID: "00000000-0000-0000-0000-000000000000"},
	}
	data, err := d.request(ctx, wireRequest{
		SourceID: 1, Definition: definition,
		Credential: sourcestream.Credential{Kind: "basic", Username: username, Secret: secret},
	}, "/servers")
	if err != nil {
		return nil, err
	}
	var servers []sourcestream.OPCDAServer
	if err := json.Unmarshal(data, &servers); err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
	}
	return servers, nil
}

func (d *RemoteFieldbus) Invoke(ctx context.Context, id int64, definition sourcestream.RuntimeSource, credential sourcestream.Credential, reference string, input any) (any, error) {
	d.sources.Store(id, struct{}{})
	data, err := d.request(ctx, wireRequest{
		SourceID: id, Revision: sourcestream.WatchConfigRevision(ctx), Definition: definition,
		Credential: credential, ResourceRef: reference, Input: input,
	}, "/invoke")
	if err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
	}
	return value, nil
}

// Watch forwards the adapter's polled stream to the caller until it ends.
func (d *RemoteFieldbus) Watch(ctx context.Context, id int64, definition sourcestream.RuntimeSource, credential sourcestream.Credential, emit func(Input) error) error {
	defer sourcestream.ReportWatchReady(ctx, false)
	if emit == nil {
		return ErrProtocol
	}
	d.sources.Store(id, struct{}{})
	raw, err := marshalNoEscape(wireRequest{Acquisition: definition.WatchIndustrial, PollOnce: definition.WatchOnce,
		SourceID: id, Revision: sourcestream.WatchConfigRevision(ctx), Definition: definition, Credential: credential,
	})
	if err != nil || len(raw) > wireLimit {
		return ErrProtocol
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://source-runtime/"+string(d.protocol)+"/watch", bytes.NewReader(raw))
	if err != nil {
		return ErrProtocol
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := d.http.Do(request)
	if err != nil {
		return sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnavailable, err), sourcestream.NativeErrorInfo(err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return sourcestream.ErrUnavailable
	}
	if definition.WatchOnce && response.Header.Get("X-Tier0-Poll-Once") != "1" {
		return sourcestream.ErrUnavailable
	}
	if response.Header.Get("X-Tier0-Watch-Ready") == "1" {
		sourcestream.ReportWatchReady(ctx, true)
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 4096), wireLimit)
	for scanner.Scan() {
		if len(scanner.Bytes()) > wireLimit {
			return ErrProtocol
		}
		var envelope struct {
			SampleTime    int64                           `json:"sampleTime,omitempty"`
			PointStatus   string                          `json:"pointStatus,omitempty"`
			RoundComplete bool                            `json:"roundComplete"`
			ResourceRef   string                          `json:"resourceRef"`
			Data          json.RawMessage                 `json:"data"`
			ReceivedAt    int64                           `json:"receivedAt"`
			Error         string                          `json:"error"`
			Diagnostic    *sourcestream.NativeErrorDetail `json:"diagnostic"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &envelope); err != nil {
			return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
		}
		if envelope.Error != "" {
			return wireDriverError(envelope.Error, envelope.Diagnostic)
		}
		if definition.WatchOnce && envelope.RoundComplete {
			return nil
		}
		if envelope.ResourceRef == "" {
			return ErrProtocol
		}
		var value any
		if len(envelope.Data) > 0 {
			if err := json.Unmarshal(envelope.Data, &value); err != nil {
				return sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err))
			}
		}
		if err := emit(Input{PointSampleTime: envelope.SampleTime, PointStatus: envelope.PointStatus, ResourceRef: envelope.ResourceRef, Data: value, ReceivedAt: envelope.ReceivedAt}); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return sourcestream.WithNativeError(errors.Join(ErrProtocol, scanner.Err()), sourcestream.NativeErrorInfo(scanner.Err()))
}

func (d *RemoteFieldbus) ReleaseSource(id int64) {
	d.sources.Delete(id)
	ctx, cancel := context.WithTimeout(context.Background(), wireOperationTimeout)
	defer cancel()
	_, _ = d.request(ctx, wireRequest{SourceID: id, Definition: sourcestream.RuntimeSource{Protocol: d.protocol}}, "/release")
}

func (d *RemoteFieldbus) Close() {
	d.sources.Range(func(key, value any) bool { d.ReleaseSource(key.(int64)); return true })
	d.http.CloseIdleConnections()
}
