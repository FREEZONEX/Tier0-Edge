package opcuaruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/streamexec"
	"github.com/gopcua/opcua/ua"
)

// Limits and timeouts of the HTTP contract, mirroring server.mjs.
const (
	maxRequestBody        = 1024 * 1024
	maxHandlerConcurrency = 128
	handlerTimeout        = 30 * time.Second
	maxEndpointLength     = 2048
	maxResourceRefs       = 100
	defaultManagedPort    = 4841
	defaultManagedLease   = 30 * time.Second
)

// probeNodeID is Server_ServerStatus_CurrentTime, the node a client probe
// reads to prove the session works.
const probeNodeID = 2259

// skippableDescribeStatuses are the describe failures an import row may hide.
var skippableDescribeStatuses = map[string]bool{
	"BadNodeIdUnknown":    true,
	"BadUserAccessDenied": true,
	"BadNotReadable":      true,
}

// streamWatch, streamDiscoveryWatch and streamEndpointSecurity are the
// subscription and discovery entry points. They are variables so tests can
// script stream behavior; production points them at the real implementations.
var (
	streamWatch            = watch
	streamDiscoveryWatch   = discoveryWatch
	streamEndpointSecurity = endpointSecurity
)

// serverRole is the managed OPC UA Server adapter. Another module implements
// it; the handler only routes to it.
type serverRole interface {
	// Sync installs, renews and removes the leased Sources.
	Sync(ctx context.Context, sources []sourcestream.ManagedServerSource) (json.RawMessage, error)
	// EnsureStarted starts the listener if it is not listening yet.
	EnsureStarted(ctx context.Context) error
	// Resources declares the nodes of one Server-role Source.
	Resources(body Request) ([]sourcestream.NativeResource, error)
	// Watch streams what remote clients write to one Source.
	Watch(ctx context.Context, body Request, w http.ResponseWriter) error
	// Invoke reads or updates one managed node on Backend's request.
	Invoke(body Request) (json.RawMessage, error)
	// Validate checks a Server-role request.
	Validate(body Request) error
}

// Config configures the OPC UA adapter.
type Config struct {
	PKIRoot         string        // certificate store root
	ManagedPort     int           // listener port of the managed server
	ManagedHostname string        // hostname the managed server advertises
	ManagedLease    time.Duration // lease of a managed Source
	ClientIdle      time.Duration // idle retirement of client sessions
}

// Adapter serves the OPC UA contract under one private socket path.
type Adapter struct {
	managed  serverRole
	sessions *sessionPool

	// The managed server module owns its listener and lease; the adapter only
	// mirrors the defaults its zero values stand for.
	managedPort     int
	managedHostname string
	managedLease    time.Duration

	// pkiRoot is where an isolated certificate probe keeps its temporary store.
	pkiRoot string

	mu       sync.Mutex
	watching map[string]*watchLease
	closed   bool

	active atomic.Int32
}

// watchLease is one live /watch attempt holding its dedup key.
type watchLease struct {
	discoveryID string
	snapshot    atomic.Pointer[discoverySnapshot]
}

// New wires the adapter to its managed server.
func New(cfg Config, managed serverRole) (*Adapter, error) {
	if cfg.PKIRoot == "" {
		return nil, errors.New("opcua: pki root is required")
	}
	if cfg.ManagedPort == 0 {
		cfg.ManagedPort = defaultManagedPort
	}
	if cfg.ManagedLease == 0 {
		cfg.ManagedLease = defaultManagedLease
	}
	if cfg.ClientIdle == 0 {
		cfg.ClientIdle = defaultIdle
	}
	sessions := newSessionPool(newGOPCUAConnector(store{root: cfg.PKIRoot}), cfg.ClientIdle, maxHandlerConcurrency)
	return &Adapter{
		managed:         managed,
		sessions:        sessions,
		managedPort:     cfg.ManagedPort,
		managedHostname: cfg.ManagedHostname,
		managedLease:    cfg.ManagedLease,
		pkiRoot:         cfg.PKIRoot,
		watching:        make(map[string]*watchLease),
	}, nil
}

// Close retires every client session. Later requests fail closed.
func (a *Adapter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	a.mu.Unlock()
	return a.sessions.Close(context.Background())
}

func (a *Adapter) isClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

// acquireWatch claims a dedup key for one attempt, rejecting a duplicate.
func (a *Adapter) acquireWatch(key string, lease *watchLease) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, busy := a.watching[key]; busy {
		return false
	}
	if lease.discoveryID != "" {
		for _, current := range a.watching {
			if current.discoveryID == lease.discoveryID {
				return false
			}
		}
	}
	a.watching[key] = lease
	return true
}

// releaseWatch drops one attempt's lease only while it still owns the key, so
// a replaced subscription never removes its replacement's entry.
func (a *Adapter) releaseWatch(key string, lease *watchLease) {
	if lease == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.watching[key] == lease {
		delete(a.watching, key)
	}
}

func (a *Adapter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	target := req.URL.RequestURI()
	if req.Method == http.MethodGet && target == "/readyz" {
		if a.isClosed() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if req.Method == http.MethodGet && req.URL.EscapedPath() == "/watch/points" {
		a.serveDiscoveryPoints(w, req)
		return
	}
	if req.Method != http.MethodPost || !handlerRoutes[target] {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.isClosed() {
		writeEnvelope(w, nil, fail(codeUnavailable), false)
		return
	}
	// One attempt owns a concurrency slot before any body work.
	for {
		current := a.active.Load()
		if current >= maxHandlerConcurrency {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if a.active.CompareAndSwap(current, current+1) {
			break
		}
	}
	defer a.active.Add(-1)

	// A canceled request ends subscriptions; every other operation also runs
	// under the 30s deadline the Node server set on its controller.
	ctx := req.Context()
	if target != "/watch" {
		var cancel context.CancelFunc
		timeout := handlerTimeout
		if target == "/structure" {
			timeout = sourcestream.StructureScanTimeout
		}
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	tracked := &trackedWriter{ResponseWriter: w}

	raw, err := readHandlerBody(req)
	var body Request
	if err == nil {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		err = fail(codeProtocolFailed)
	}
	var (
		result    any
		uncertain bool
	)
	if err == nil && target == "/watch" && body.Discovery != nil {
		if id := req.Header.Get("X-Tier0-Discovery-Watch"); id != "" {
			if !validDiscoveryID(id) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body.watch = &watchLease{discoveryID: id}
		}
	}
	if err == nil {
		switch target {
		case "/endpoints":
			result, err = a.serveEndpoints(ctx, raw)
		case "/certificates/probe":
			result, err = a.serveCertificateProbe(ctx, &body)
		case "/certificates/client":
			result, err = a.serveClientCertificate(&body)
		case "/release":
			result, err = a.serveRelease(ctx, &body)
		case "/managed/sync":
			result, err = a.serveSync(ctx, raw)
		default:
			result, err = a.serveSource(ctx, tracked, target, &body, &uncertain)
		}
	}
	switch {
	case err != nil && !tracked.headerWritten:
		writeEnvelope(tracked, nil, err, uncertain)
	case err != nil:
		// The subscription already moved the head; append one error line.
		line := mustJSON(errorEnvelope{Error: wireCode(err, uncertain), Diagnostic: diagnosticOf(err)})
		_, _ = tracked.Write(append(line, '\n'))
	case !tracked.headerWritten:
		writeEnvelope(tracked, result, nil, false)
	}
}

// handlerRoutes lists the POST paths the contract serves.
var handlerRoutes = map[string]bool{
	"/endpoints":           true,
	"/certificates/probe":  true,
	"/certificates/client": true,
	"/structure":           true,
	"/probe":               true,
	"/discover":            true,
	"/invoke":              true,
	"/watch":               true,
	"/release":             true,
	"/managed/sync":        true,
}

// Acquisition carries the complete point selection. Other calls retain their envelope limit.
func readHandlerBody(req *http.Request) ([]byte, error) {
	limit := maxRequestBody
	switch req.URL.Path {
	case "/watch", "/discover", "/probe", "/certificates/probe", "/invoke":
		limit = streamexec.MaxExchangeBytes
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, int64(limit)+1))
	if err != nil {
		return nil, fail(codeProtocolFailed)
	}
	if len(raw) > limit {
		return nil, fail(codeProtocolFailed)
	}
	if len(raw) > maxRequestBody && req.URL.Path != "/watch" && req.URL.Path != "/discover" {
		var body struct {
			Definition json.RawMessage `json:"definition"`
		}
		if json.Unmarshal(raw, &body) != nil || len(raw)-len(body.Definition) > maxRequestBody || len(body.Definition) > streamexec.MaxProgramDataBytes {
			return nil, fail(codeProtocolFailed)
		}
	}
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fail(codeProtocolFailed)
	}
	return raw, nil
}

// trackedWriter records whether the response head moved, so the handler knows
// when a subscription took the response over.
type trackedWriter struct {
	http.ResponseWriter
	headerWritten bool
}

func (w *trackedWriter) WriteHeader(status int) {
	w.headerWritten = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *trackedWriter) Write(data []byte) (int, error) {
	w.headerWritten = true
	return w.ResponseWriter.Write(data)
}

// Flush forwards so watch streams keep their chunked flushing.
func (w *trackedWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// dataEnvelope and errorEnvelope are the two response shapes Backend parses.
type dataEnvelope struct {
	Data any `json:"data"`
}

type errorEnvelope struct {
	Error      string                          `json:"error"`
	Diagnostic *sourcestream.NativeErrorDetail `json:"diagnostic"`
}

// writeEnvelope writes the one JSON envelope of the contract. HTML escaping
// stays off, the way JSON.stringify wrote every payload.
func writeEnvelope(w http.ResponseWriter, data any, err error, uncertain bool) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	var payload any = dataEnvelope{Data: data}
	if err != nil {
		payload = errorEnvelope{Error: wireCode(err, uncertain), Diagnostic: diagnosticOf(err)}
	}
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(payload)
}

// diagnosticOf is error.diagnostic || errorDetail(error) of the Node server.
func diagnosticOf(err error) *sourcestream.NativeErrorDetail {
	var failure *Error
	if errors.As(err, &failure) {
		if failure.Diagnostic != nil {
			return failure.Diagnostic
		}
		// errorDetail of a bare Node failure kept its own code as the code.
		return &sourcestream.NativeErrorDetail{Code: failure.Code, Message: failure.Code}
	}
	return errorDetail(err)
}

// serveEndpoints reports the security a remote endpoint offers.
func (a *Adapter) serveEndpoints(ctx context.Context, raw []byte) (any, error) {
	var wire endpointsWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fail(codeProtocolFailed)
	}
	if utf16Length(wire.Endpoint) > maxEndpointLength {
		return nil, fail(codeProtocolFailed)
	}
	return streamEndpointSecurity(ctx, wire.Endpoint)
}

// endpointsWire carries the endpoint field, which only /endpoints reads.
type endpointsWire struct {
	Endpoint string `json:"endpoint"`
}

func (a *Adapter) serveClientCertificate(body *Request) (string, error) {
	if body.SourceID < 1 || body.Definition.OPCUA == nil {
		return "", fail(codeProtocolFailed)
	}
	pinned, err := pinnedServerCertificate(body.Definition.OPCUA.ServerCertificate)
	if err != nil {
		return "", err
	}
	path := filepath.Join((store{root: a.pkiRoot}).sourceDirectory(body.SourceID, pinned), ownCertificateRelPath)
	certificate, err := readCertificateFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fail(codeCredentialInvalid)
	}
	return string(encodeCertificatePEM(certificate.Raw)), nil
}

// serveCertificateProbe verifies one candidate identity against the device.
// The probe runs on its own temporary PKI store, so a candidate that fails or
// succeeds never adds trust or an identity to the Source's persistent store.
func (a *Adapter) serveCertificateProbe(ctx context.Context, body *Request) (any, error) {
	definition, err := validateClient(*body, true)
	if err != nil {
		return nil, err
	}
	config := definition.OPCUA
	values := body.Credential.Values
	if config.SecurityMode != "SignAndEncrypt" || strings.TrimSpace(config.ServerCertificate) == "" ||
		values["clientCertificatePem"] == "" || len(config.NodeIDs) == 0 || body.SourceID < 1 {
		return nil, fail(codeCredentialInvalid)
	}
	dir, err := os.MkdirTemp(a.pkiRoot, "candidate-")
	if err != nil {
		return nil, failWith(codeUnavailable, err)
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, failWith(codeUnavailable, err)
	}
	conn, err := newGOPCUAConnector(store{root: dir}).Connect(ctx, *body, Lease{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	nodeID, err := parseNodeID(config.NodeIDs[0])
	if err != nil {
		return nil, fail(codeProtocolFailed)
	}
	results, err := conn.Read(ctx, &ua.ReadValueID{NodeID: nodeID, AttributeID: ua.AttributeIDValue})
	if err != nil {
		return nil, failWith(codeCertificateReadFailed, err)
	}
	if len(results) != 1 || results[0].Status != ua.StatusOK || results[0].Value == nil || results[0].Value.Value() == nil {
		return nil, fail(codeCertificateReadFailed)
	}
	return map[string]any{"verified": true}, nil
}

// serveRelease retires one Source's client sessions.
func (a *Adapter) serveRelease(ctx context.Context, body *Request) (any, error) {
	if body.SourceID < 1 {
		return nil, fail(codeProtocolFailed)
	}
	if err := a.sessions.ReleaseSource(ctx, body.SourceID); err != nil {
		return nil, err
	}
	return releasedWire{Released: true}, nil
}

// releasedWire is the release acknowledgement.
type releasedWire struct {
	Released bool `json:"released"`
}

// serveSync forwards the leased Source set to the managed server.
func (a *Adapter) serveSync(ctx context.Context, raw []byte) (any, error) {
	if a.managed == nil {
		return nil, fail(codeUnavailable)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fail(codeProtocolFailed)
	}
	rawSources, present := fields["sources"]
	if !present {
		return nil, fail(codeProtocolFailed)
	}
	var sources *[]sourcestream.ManagedServerSource
	if err := json.Unmarshal(rawSources, &sources); err != nil || sources == nil {
		return nil, fail(codeProtocolFailed)
	}
	return a.managed.Sync(ctx, *sources)
}

// serveSource dispatches one Source operation to its role.
func (a *Adapter) serveSource(ctx context.Context, w *trackedWriter, path string, body *Request, uncertain *bool) (any, error) {
	if path != "/probe" && body.SourceID < 1 {
		return nil, fail(codeProtocolFailed)
	}
	if path == "/watch" {
		key, err := watchKeyOf(*body)
		if err != nil {
			return nil, err
		}
		lease := body.watch
		if lease == nil {
			lease = &watchLease{}
		}
		if !a.acquireWatch(key, lease) {
			return nil, fail(codeAlreadyWatching)
		}
		// A disconnect releases the key before slow protocol cleanup, the way
		// the abort listener did; the ownership guard keeps a replaced
		// subscription's entry intact.
		stop := context.AfterFunc(ctx, func() { a.releaseWatch(key, lease) })
		defer func() {
			stop()
			a.releaseWatch(key, lease)
		}()
	}
	if path == "/discover" && body.ResourceRefs != nil {
		// Batch imports carry their own scope rules.
		if body.Definition.Role == sourcestream.ServerRole || body.Parent != "" ||
			len(body.ResourceRefs) < 1 || len(body.ResourceRefs) > maxResourceRefs {
			return nil, fail(codeProtocolFailed)
		}
		for _, ref := range body.ResourceRefs {
			if _, ok := sourcestream.OPCUANodeIDFromRef(ref); !ok {
				return nil, fail(codeProtocolFailed)
			}
		}
	}
	if body.Definition.Role == sourcestream.ServerRole {
		if path == "/structure" {
			return nil, fail(codeResourceScope)
		}
		return a.serveManaged(ctx, w, path, body, uncertain)
	}
	return a.serveClient(ctx, w, path, body, uncertain)
}

// serveManaged routes one Server-role Source to the managed adapter.
func (a *Adapter) serveManaged(ctx context.Context, w *trackedWriter, path string, body *Request, uncertain *bool) (any, error) {
	// The managed server is an optional capability: an adapter built without
	// one still serves every client-role operation and reports the Server
	// role as unavailable instead of failing the whole process.
	if a.managed == nil {
		return nil, fail(codeUnavailable)
	}
	if err := a.managed.Validate(*body); err != nil {
		return nil, err
	}
	switch path {
	case "/probe":
		if err := a.managed.EnsureStarted(ctx); err != nil {
			return nil, err
		}
		return managedProbe{Health: "healthy", ListenerReady: true}, nil
	case "/discover":
		if err := a.managed.EnsureStarted(ctx); err != nil {
			return nil, err
		}
		if body.Parent != "" {
			return nil, fail(codeResourceScope)
		}
		resources, err := a.managed.Resources(*body)
		if err != nil {
			return nil, err
		}
		if resources == nil {
			resources = []sourcestream.NativeResource{}
		}
		return resources, nil
	case "/watch":
		if err := a.managed.Watch(ctx, *body, w); err != nil {
			return nil, err
		}
		return nil, nil
	default:
		*uncertain = true
		return a.managed.Invoke(*body)
	}
}

// managedProbe is the Server-role probe answer.
type managedProbe struct {
	Health        string `json:"health"`
	ListenerReady bool   `json:"listenerReady"`
	DeviceOnline  any    `json:"deviceOnline"`
}

// serveClient validates and runs one client-role operation on the Source's
// pooled session.
func (a *Adapter) serveClient(ctx context.Context, w *trackedWriter, path string, body *Request, uncertain *bool) (any, error) {
	if body.FreshSession && path != "/probe" {
		return nil, fail(codeProtocolFailed)
	}
	definition, err := validateClient(*body, path == "/watch" || path == "/invoke" || path == "/structure")
	if err != nil {
		return nil, err
	}
	if path == "/probe" && body.ResourceRef != "" {
		if !body.FreshSession {
			return nil, fail(codePointReadFailed)
		}
		target, err := selectedNode(*body, definition)
		if err != nil || body.ResourceRef != "opcua:"+nodeIDString(target) {
			return nil, fail(codePointReadFailed)
		}
		err = a.sessions.Run(ctx, *body, func(conn connection, runCtx context.Context) error {
			values, err := conn.Read(runCtx, &ua.ReadValueID{NodeID: target, AttributeID: ua.AttributeIDValue})
			if err != nil {
				return failWith(codePointReadFailed, err)
			}
			if len(values) != 1 || values[0] == nil {
				return fail(codePointReadFailed)
			}
			if !hasGoodSeverity(values[0].Status) {
				return failWith(codePointReadFailed, statusFailure(values[0].Status))
			}
			if values[0].Value == nil || values[0].Value.Value() == nil {
				return fail(codePointReadFailed)
			}
			return nil
		}, false)
		if err != nil {
			return nil, err
		}
		return healthWire{Health: "healthy", CheckedResourceRef: body.ResourceRef}, nil
	}
	var result any
	err = a.sessions.Run(ctx, *body, func(conn connection, runCtx context.Context) error {
		var actionErr error
		result, actionErr = a.clientAction(runCtx, conn, path, definition, body, w, uncertain)
		return actionErr
	}, path == "/watch")
	if err != nil {
		return nil, err
	}
	return result, nil
}

// clientAction performs one operation on a live session.
func (a *Adapter) clientAction(ctx context.Context, conn connection, path string, definition *sourcestream.SourceDefinition, body *Request, w *trackedWriter, uncertain *bool) (any, error) {
	switch path {
	case "/probe":
		values, err := conn.Read(ctx, &ua.ReadValueID{NodeID: ua.NewNumericNodeID(0, probeNodeID), AttributeID: ua.AttributeIDValue})
		if err != nil {
			return nil, err
		}
		if len(values) != 1 || values[0] == nil {
			return nil, fail(codeProtocolFailed)
		}
		if err := statusFailure(values[0].Status); err != nil {
			return nil, err
		}
		return healthWire{Health: "healthy"}, nil
	case "/discover":
		return clientDiscover(ctx, conn, definition, body)
	case "/structure":
		return structureSnapshot(ctx, conn, body)
	case "/watch":
		if body.Discovery != nil {
			return nil, streamDiscoveryWatch(ctx, conn, *body, w)
		}
		if body.Method == "poll" {
			return nil, pollFixedPoints(ctx, conn, definition, *body, w)
		}
		if body.Method != "" && body.Method != "subscribe" {
			return nil, fail(codeProtocolFailed)
		}
		return nil, streamWatch(ctx, conn, definition, *body, w)
	default:
		*uncertain = true
		return invoke(ctx, conn, definition, *body)
	}
}

// healthWire is the probe answer of a working client session.
type healthWire struct {
	Health             string `json:"health"`
	CheckedResourceRef string `json:"checkedResourceRef,omitempty"`
}

// clientDiscover resolves the resource list of a client-role Source.
func clientDiscover(ctx context.Context, conn connection, definition *sourcestream.SourceDefinition, body *Request) (any, error) {
	s := &metadataReadSession{session: conn}
	if body.SelectionOnly {
		if body.ResourceRefs != nil || (body.Parent != "" && len(definition.OPCUA.NodeIDs) > 0) {
			return nil, fail(codeResourceScope)
		}
		s.requestedLimit = selectionBatchSize
		return discoverSelection(ctx, s, body.Parent, definition.OPCUA.NodeIDs)
	}
	resolve := newTypeResolver(s)
	config := definition.OPCUA
	if body.ResourceRefs != nil {
		ids := make([]*ua.NodeID, 0, len(body.ResourceRefs))
		seen := make(map[string]bool, len(body.ResourceRefs))
		for _, ref := range body.ResourceRefs {
			// An unresolvable import row is absent from the result.
			id, err := parseNodeID(trimResourcePrefix(ref))
			if err != nil {
				continue
			}
			if seen[nodeIDString(id)] {
				continue
			}
			seen[nodeIDString(id)] = true
			ids = append(ids, id)
		}
		// Existing configured Sources keep their declared discovery scope.
		if len(config.NodeIDs) > 0 {
			allowed := make(map[string]bool, len(config.NodeIDs))
			for _, id := range config.NodeIDs {
				parsed, err := parseNodeID(id)
				if err != nil {
					return nil, failWith(codeProtocolFailed, err)
				}
				allowed[nodeIDString(parsed)] = true
			}
			for _, id := range ids {
				if !allowed[nodeIDString(id)] {
					return nil, fail(codeResourceScope)
				}
			}
		}
		namespaces, err := conn.NamespaceArray(ctx)
		if err != nil {
			return nil, err
		}
		found := []sourcestream.NativeResource{}
		for _, id := range ids {
			resource, err := describe(ctx, s, id, namespaces, resolve)
			if err != nil {
				var status ua.StatusCode
				if errors.As(err, &status) && skippableDescribeStatuses[statusName(status)] {
					continue
				}
				return nil, err
			}
			if hasModel(resource.Models, sourcestream.Publish) {
				found = append(found, *resource)
			}
		}
		return found, nil
	}
	// Connection-only Sources browse the actual address space.
	if body.Parent == "" && len(config.NodeIDs) > 0 {
		namespaces, err := conn.NamespaceArray(ctx)
		if err != nil {
			return nil, err
		}
		items := make([]sourcestream.NativeResource, 0, len(config.NodeIDs))
		for _, id := range config.NodeIDs {
			parsed, err := parseNodeID(id)
			if err != nil {
				return nil, failWith(codeProtocolFailed, err)
			}
			resource, err := describe(ctx, s, parsed, namespaces, resolve)
			if err != nil {
				return nil, err
			}
			items = append(items, *resource)
		}
		return items, nil
	}
	return discover(ctx, s, body.Parent, resolve)
}

// watchKeyOf builds the dedup key of a /watch request: the Source id, the
// config revision and a SHA-256 over the connection definition without its
// display fields and with sorted node ids, plus the discovery scope flags.
// Credentials never enter the key, and the key is never logged.
func watchKeyOf(body Request) (string, error) {
	if body.Definition.OPCUA == nil {
		// The Node server's scope clone dereferenced definition.opcua here.
		return "", fail(codeProtocolFailed)
	}
	raw, err := json.Marshal(body.Definition)
	if err != nil {
		return "", fail(codeProtocolFailed)
	}
	var scope any
	if err := json.Unmarshal(raw, &scope); err != nil {
		return "", fail(codeProtocolFailed)
	}
	strip(scope, "name", "description")
	if opcua, ok := scope.(map[string]any)["opcua"].(map[string]any); ok {
		if ids, ok := opcua["nodeIds"].([]any); ok {
			sort.Slice(ids, func(i, j int) bool {
				left, _ := ids[i].(string)
				right, _ := ids[j].(string)
				return left < right
			})
		}
	}
	sum := sha256.Sum256(mustJSON([]any{scope, body.Discovery, body.PointIdentity, body.PointSchema, body.Method, body.NamespaceURIs, body.NamespaceIndexPinned, body.PollOnce}))
	return fmt.Sprintf("%d:%d:%s", body.SourceID, body.ConfigRevision, hex.EncodeToString(sum[:])), nil
}
