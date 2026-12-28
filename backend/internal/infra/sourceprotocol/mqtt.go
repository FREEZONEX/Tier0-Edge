package sourceprotocol

import (
	"backend/internal/infra/sparkplug"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	domainmqtt "backend/internal/domain/mqtt"
	"backend/internal/domain/sourcehealth"
	"backend/internal/domain/sourcestream"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/google/uuid"
)

var ErrProtocol = errors.New("SourceStream.protocolFailed")

type Input = sourcestream.SourceInput

// 驱动是执行层内部装配项，不建立用户管理实体或安装流程。
type Driver interface {
	Probe(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential) error
	Discover(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, string) ([]sourcestream.NativeResource, error)
	Invoke(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, string, any) (any, error)
}
type WatchDriver interface {
	Watch(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, func(Input) error) error
}
type Runtime struct {
	hidPreviewMu  sync.Mutex
	drivers       map[sourcestream.Protocol]Driver
	serverDrivers map[sourcestream.Protocol]Driver
	connections   *sourceConnectionPool
	asyncMQTT     mqttAsyncRegistry
	watchMu       sync.Mutex
	watches       map[string]*sourceWatch
	sharedMu      sync.Mutex
	shared        map[string]*sharedWatch
	closed        bool
}

func New() *Runtime {
	return &Runtime{drivers: make(map[sourcestream.Protocol]Driver), serverDrivers: make(map[sourcestream.Protocol]Driver), connections: newSourceConnectionPool(), watches: make(map[string]*sourceWatch)}
}
func (r *Runtime) RegisterServer(protocol sourcestream.Protocol, driver Driver) {
	if pooled, ok := driver.(interface {
		withConnectionPool(*sourceConnectionPool) Driver
	}); ok {
		driver = pooled.withConnectionPool(newSourceConnectionPool())
	}
	r.serverDrivers[protocol] = driver
}
func (r *Runtime) Register(protocol sourcestream.Protocol, driver Driver) {
	if pooled, ok := driver.(interface {
		withConnectionPool(*sourceConnectionPool) Driver
	}); ok {
		driver = pooled.withConnectionPool(newSourceConnectionPool())
	}
	r.drivers[protocol] = driver
}

type sourceWatch struct {
	id            int64
	connectionKey string
	key           string
	cancel        context.CancelFunc
}

func (r *Runtime) watchContext(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential) (context.Context, func(), error) {
	key, err := sourceConnectionKey(ctx, id, def, credential)
	if err != nil {
		return nil, nil, err
	}
	scopeDef := def.Connection()
	scopeDef.Name, scopeDef.Description = "", ""
	if scopeDef.MQTT != nil {
		scopeDef.MQTT.Subscriptions = mqttSubscriptions(def)
		scopeDef.MQTT.TopicFilters = nil
		scopeDef.MQTT.QoS = 0
	}
	if scopeDef.OPCUA != nil {
		scopeDef.OPCUA.NodeIDs = append([]string(nil), def.OPCUA.NodeIDs...)
		scopeDef.OPCUA.SamplingIntervalMs = def.OPCUA.SamplingIntervalMs
		sort.Strings(scopeDef.OPCUA.NodeIDs)
	}
	raw, err := json.Marshal([]any{scopeDef, def.WatchIndustrial, def.WatchDiscovery, def.WatchPointIdentity, def.WatchPointSchema, def.WatchNamespaceURIs, def.WatchMethod, def.WatchNamespacePinned})
	if err != nil {
		return nil, nil, ErrProtocol
	}
	scopeKey := key + ":" + fmt.Sprintf("%x", sha256.Sum256(raw))
	if def.WatchOnce {
		scopeKey += ":poll-once"
	}
	if def.MQTT != nil && def.MQTT.Ephemeral {
		scopeKey += ":" + uuid.NewString()
	}
	r.watchMu.Lock()
	if r.closed {
		r.watchMu.Unlock()
		return nil, nil, sourcestream.ErrUnavailable
	}
	for ownerKey, old := range r.watches {
		if old.id == id && old.connectionKey != key {
			old.cancel()
			delete(r.watches, ownerKey)
		}
	}
	if r.watches[scopeKey] != nil || len(r.watches) >= sourcePoolLimit {
		r.watchMu.Unlock()
		return nil, nil, ErrProtocol
	}
	life, cancel := context.WithCancel(ctx)
	owner := &sourceWatch{id: id, key: scopeKey, connectionKey: key, cancel: cancel}
	r.watches[scopeKey] = owner
	r.watchMu.Unlock()
	return life, func() {
		cancel()
		r.watchMu.Lock()
		if r.watches[scopeKey] == owner {
			delete(r.watches, scopeKey)
		}
		r.watchMu.Unlock()
	}, nil
}

// Source lifecycle owns all managed connections, including a running watch.
func (r *Runtime) ReleaseSource(id int64) {
	r.watchMu.Lock()
	for key, watch := range r.watches {
		if watch.id == id {
			delete(r.watches, key)
			watch.cancel()
		}
	}
	r.watchMu.Unlock()
	r.releaseAsyncMQTT(id)
	r.connections.releaseSource(id)
	for _, driver := range r.lifecycleDrivers() {
		if lifecycle, ok := driver.(interface{ ReleaseSource(int64) }); ok {
			lifecycle.ReleaseSource(id)
		}
	}
}

func (r *Runtime) Close() {
	r.watchMu.Lock()
	if r.closed {
		r.watchMu.Unlock()
		return
	}
	r.closed = true
	for id, watch := range r.watches {
		delete(r.watches, id)
		watch.cancel()
	}
	r.watchMu.Unlock()
	r.closeAsyncMQTT()
	r.connections.close()
	for _, driver := range r.lifecycleDrivers() {
		if lifecycle, ok := driver.(interface{ Close() }); ok {
			lifecycle.Close()
		}
	}
}

// The OPC UA bridge serves both roles. Calling its lifecycle twice could
// retire a replacement session created between the two cleanup requests.
func (r *Runtime) lifecycleDrivers() []Driver {
	seen := make(map[Driver]bool)
	result := []Driver{}
	for _, drivers := range []map[sourcestream.Protocol]Driver{r.drivers, r.serverDrivers} {
		for _, driver := range drivers {
			if driver == nil {
				continue
			}
			if reflect.TypeOf(driver).Comparable() {
				if seen[driver] {
					continue
				}
				seen[driver] = true
			}
			result = append(result, driver)
		}
	}
	return result
}

func (r *Runtime) isClosed() bool {
	r.watchMu.Lock()
	defer r.watchMu.Unlock()
	return r.closed
}

func (r *Runtime) withMQTT(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, action func(context.Context, mqtt.Client) (any, error)) (any, error) {
	if def.LocalBroker || (def.MQTT != nil && def.MQTT.DeviceIdentity) {
		if r.isClosed() {
			return nil, sourcestream.ErrUnavailable
		}
		client, err := mqttConnection(ctx, id, def, credential)
		if err != nil {
			return nil, err
		}
		defer client.Disconnect(100)
		return action(ctx, client)
	}
	entry, err := r.connections.entry(ctx, id, def, credential)
	if err != nil {
		return nil, err
	}
	connect := func(ctx context.Context) (any, func(), error) {
		client, err := mqttConnection(ctx, id, def, credential)
		if err != nil {
			return nil, nil, err
		}
		return client, func() { client.Disconnect(100) }, nil
	}
	return r.connections.withEntry(ctx, entry, connect, func(ctx context.Context, value any) (any, error) {
		client := value.(mqtt.Client)
		if !client.IsConnectionOpen() {
			// A known-closed transport can be replaced before any dispatch.
			// Never retry action: losing a publish/reply may mean the device
			// already acted. Keep Source generation and cancellation ownership.
			next, err := r.connections.replaceValue(ctx, entry, connect)
			if err != nil {
				return nil, err
			}
			client = next.(mqtt.Client)
		}
		return action(ctx, client)
	})
}

func waitMQTT(ctx context.Context, token mqtt.Token) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-token.Done():
		if err := token.Error(); err != nil {
			kind := ErrProtocol
			if errors.Is(err, packets.ErrorRefusedBadUsernameOrPassword) || errors.Is(err, packets.ErrorRefusedNotAuthorised) {
				kind = sourcestream.ErrCredential
			}
			detail := sourcestream.NativeErrorInfo(err)
			if conn, ok := token.(*mqtt.ConnectToken); ok && conn.ReturnCode() != 0 {
				detail.Code = strconv.Itoa(int(conn.ReturnCode()))
			}
			return sourcestream.WithNativeError(errors.Join(kind, err), detail)
		}
		return nil
	}
}
func mqttConnection(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential) (mqtt.Client, error) {
	return connectMQTT(ctx, id, def, credential, false, nil)
}

// Watch groups share Source ownership, not MQTT client identities. Display
// fields and credentials never participate in this subscription-scope suffix.
func mqttSubscriptions(def sourcestream.SourceDefinition) map[string]byte {
	subscriptions := map[string]byte{}
	for _, filter := range def.MQTT.TopicFilters {
		subscriptions[filter] = byte(def.MQTT.QoS)
	}
	for filter, qos := range def.MQTT.Subscriptions {
		subscriptions[filter] = qos
	}
	return subscriptions
}

func mqttWatchScope(def sourcestream.SourceDefinition) string {
	subscriptions := mqttSubscriptions(def)
	raw, _ := json.Marshal(subscriptions)
	if def.MQTT != nil && def.MQTT.PayloadFormat == sparkplug.Format {
		raw = append(raw, []byte("\x00"+sparkplug.Format)...)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func connectMQTT(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, watch bool, lost func(mqtt.Client, error), handlers ...mqtt.MessageHandler) (mqtt.Client, error) {
	if def.Protocol != sourcestream.MQTT || def.MQTT == nil {
		return nil, ErrProtocol
	}
	endpoint, err := url.Parse(def.Endpoint)
	if err != nil || (endpoint.Scheme != "mqtt" && endpoint.Scheme != "mqtts") {
		return nil, ErrProtocol
	}
	endpoint.Scheme = map[string]string{"mqtt": "tcp", "mqtts": "ssl"}[endpoint.Scheme]
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := 5 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	if timeout <= 0 {
		return nil, context.DeadlineExceeded
	}
	options := mqtt.NewClientOptions().AddBroker(endpoint.String()).SetClientID(fmt.Sprintf("source-%d-%s-%s", id, def.MQTT.ClientID, uuid.NewString()[:8])).SetCleanSession(true).SetAutoReconnect(false).SetConnectTimeout(timeout).SetWriteTimeout(timeout).SetOrderMatters(false)
	if def.MQTT.KeepAliveSeconds != nil {
		options.SetKeepAlive(time.Duration(*def.MQTT.KeepAliveSeconds) * time.Second)
	}
	if watch && !def.MQTT.Ephemeral {
		// Each watcher installs exactly the current plan set; never resume stale subscriptions.
		// Broker-side offline buffering is not retained across watcher reconnections.
		options.SetClientID(fmt.Sprintf("source-%d-%s-acquire-%s", id, def.MQTT.ClientID, mqttWatchScope(def))).SetCleanSession(true).SetAutoAckDisabled(true).SetOrderMatters(true)
		options.SetConnectionLostHandler(lost)
	}
	if def.LocalBroker {
		var lease *domainmqtt.TopicObserver
		if def.LocalBrokerPublishTopic != "" {
			lease, err = domainmqtt.CreateLocalBrokerPublisher(ctx, def.LocalBrokerPublishTopic)
		} else {
			filters := make([]string, 0)
			for topic := range mqttSubscriptions(def) {
				filters = append(filters, topic)
			}
			lease, err = domainmqtt.CreateLocalBrokerObserver(ctx, filters)
		}
		if err != nil {
			return nil, err
		}
		options.SetClientID(lease.ClientID).SetUsername(lease.Username).SetPassword(lease.Password)
	}
	if len(handlers) > 0 {
		// Persistent sessions may deliver queued messages before SUBSCRIBE.
		options.SetDefaultPublishHandler(handlers[0])
	}
	config, err := sourcestream.MQTTClientTLS(def, credential)
	if err != nil {
		return nil, err
	}
	if !def.LocalBroker && credential.Kind == "basic" {
		options.SetUsername(credential.Username).SetPassword(credential.Secret)
	}
	if config != nil {
		options.SetTLSConfig(config)
	}
	if def.MQTT.DeviceIdentity {
		release, ok := reserveMQTTDevice(endpoint.Host, def.MQTT.ClientID)
		if !ok {
			return nil, errors.New("MQTT device identity is already in use")
		}
		options.SetProtocolVersion(4).SetClientID(def.MQTT.ClientID)
		previous := options.OnConnectionLost
		options.SetConnectionLostHandler(func(client mqtt.Client, err error) {
			release()
			if previous != nil {
				previous(client, err)
			}
		})
		client := mqtt.NewClient(options)
		if err = waitMQTT(ctx, client.Connect()); err != nil {
			client.Disconnect(0)
			release()
			return nil, err
		}
		closeDevice := release
		if watch && id > 0 {
			key, err := sourceConnectionKey(ctx, id, def, credential)
			if err != nil {
				client.Disconnect(0)
				release()
				return nil, err
			}
			mqttWatchPublishers.Store(key, client)
			cleanup := release
			closeDevice = sync.OnceFunc(func() { mqttWatchPublishers.CompareAndDelete(key, client); cleanup() })
		}
		return &deviceMQTTClient{Client: client, release: closeDevice}, nil
	}
	client := mqtt.NewClient(options)
	if err = waitMQTT(ctx, client.Connect()); err != nil {
		client.Disconnect(0)
		return nil, err
	}
	return client, nil
}
func (r *Runtime) Probe(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential) error {
	if r.isClosed() {
		return sourcestream.ErrUnavailable
	}
	if def.Protocol == sourcestream.USBHID {
		return watchHID(ctx, def, nil)
	}
	if def.ConnectionRole() == sourcestream.ServerRole {
		if driver := r.serverDrivers[def.Protocol]; driver != nil {
			return driver.Probe(ctx, id, def, credential)
		}
		return sourcestream.ErrUnavailable
	}
	switch def.Protocol {
	case sourcestream.MQTT:
		if def.MQTT != nil {
			options := *def.MQTT
			options.Ephemeral = true
			def.MQTT = &options
		}
		_, err := r.withMQTT(ctx, id, def, credential, func(context.Context, mqtt.Client) (any, error) { return nil, nil })
		switch {
		case errors.Is(err, packets.ErrorRefusedBadProtocolVersion), errors.Is(err, packets.ErrorRefusedIDRejected), errors.Is(err, packets.ErrorProtocolViolation):
			return sourcehealth.Fail("protocol", "SOURCE_PROTOCOL_MISMATCH", "MQTT broker rejected the connection handshake", err)
		case errors.Is(err, packets.ErrorRefusedServerUnavailable):
			return sourcehealth.Fail("connect", "SOURCE_CONNECTION_UNAVAILABLE", "MQTT broker reported that it is unavailable", err)
		}
		return err
	default:
		if driver := r.drivers[def.Protocol]; driver != nil {
			return driver.Probe(ctx, id, def, credential)
		}
		return sourcestream.ErrUnavailable
	}
}
func (r *Runtime) Discover(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, parent string) ([]sourcestream.NativeResource, error) {
	if r.isClosed() {
		return nil, sourcestream.ErrUnavailable
	}
	if def.Protocol == sourcestream.USBHID {
		if parent != "" {
			return []sourcestream.NativeResource{}, nil
		}
		if err := watchHID(ctx, def, nil); err != nil {
			return nil, err
		}
		return []sourcestream.NativeResource{{ID: sourcestream.HIDTextResource, Name: "Text", Models: []sourcestream.AccessModel{sourcestream.Publish}}}, nil
	}
	if def.ConnectionRole() == sourcestream.ServerRole {
		if driver := r.serverDrivers[def.Protocol]; driver != nil {
			return driver.Discover(ctx, id, def, credential, parent)
		}
		return nil, sourcestream.ErrUnavailable
	}
	switch def.Protocol {
	case sourcestream.MQTT:
		connection := def.Connection()
		// Discovery subscribes for a full sampling window. A temporary lease keeps
		// its subscriptions and unversioned context off the Stream publish connection.
		if connection.MQTT != nil {
			connection.MQTT.Ephemeral = true
		}
		if def.LocalBroker {
			connection.MQTT.TopicFilters, _ = mqttDiscoveryFilters(def.MQTT.TopicFilters, parent)
		}
		result, err := r.withMQTT(ctx, id, connection, credential, func(ctx context.Context, client mqtt.Client) (any, error) {
			items, err := discoverMQTT(ctx, client, def, parent)
			return items, err
		})
		if err != nil {
			return nil, err
		}
		return result.([]sourcestream.NativeResource), nil
	default:
		if driver := r.drivers[def.Protocol]; driver != nil {
			return driver.Discover(ctx, id, def, credential, parent)
		}
		return nil, sourcestream.ErrUnavailable
	}
}

const maxMQTTSamplePayloadBytes = 4096

func mqttDiscoveryFilters(configured []string, parent string) ([]string, bool) {
	trimmedParent := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(parent), "mqtt:"))
	if len(configured) == 0 {
		if trimmedParent != "" && !strings.ContainsAny(trimmedParent, " \t\r\n") {
			return []string{trimmedParent}, false
		}
		return []string{"#"}, true
	}
	return configured, false
}

func truncateMQTTPayload(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	if len(raw) > maxMQTTSamplePayloadBytes {
		raw = raw[:maxMQTTSamplePayloadBytes]
	}
	return strings.ToValidUTF8(string(raw), "")
}

func discoverMQTT(ctx context.Context, client mqtt.Client, def sourcestream.SourceDefinition, parent string) ([]sourcestream.NativeResource, error) {
	filters, usedDefaultWildcard := mqttDiscoveryFilters(def.MQTT.TopicFilters, parent)
	defer func() {
		if len(filters) > 0 {
			client.Unsubscribe(filters...).WaitTimeout(time.Second)
		}
	}()
	var err error
	seen := map[string]sourcestream.NativeResource{}
	var lock sync.Mutex
	for _, filter := range filters {
		if !usedDefaultWildcard && len(def.MQTT.TopicFilters) > 0 {
			resource := mqttResource(filter, false)
			if strings.ContainsAny(filter, "+#") {
				// A configured input filter is selectable even before a device
				// publishes. It is not a valid destination for an MQTT publish.
				resource.Models = []sourcestream.AccessModel{sourcestream.Publish}
				resource.Metadata["topicFilter"] = true
			}
			lock.Lock()
			seen[filter] = resource
			lock.Unlock()
		}
		if err = waitMQTT(ctx, client.Subscribe(filter, byte(def.MQTT.QoS), func(_ mqtt.Client, message mqtt.Message) {
			topic := message.Topic()
			if (def.LocalBroker && !domainmqtt.LocalBrokerTopic(topic)) || (usedDefaultWildcard && strings.HasPrefix(topic, "$SYS/")) {
				return
			}
			lock.Lock()
			if len(seen) < 1000 || seen[topic].ID != "" {
				res := mqttResource(topic, true)
				if sample := truncateMQTTPayload(message.Payload()); sample != "" {
					res.Metadata["samplePayload"] = sample
				}
				seen[topic] = res
			}
			lock.Unlock()
		})); err != nil {
			return nil, err
		}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(1500 * time.Millisecond):
	}
	lock.Lock()
	defer lock.Unlock()
	for _, topic := range def.MQTT.PublishTopics {
		resource, exists := seen[topic]
		if !exists {
			resource = mqttResource(topic, false)
			resource.Models = []sourcestream.AccessModel{sourcestream.Subscribe}
		}
		resource.Metadata["publishTopic"] = true
		seen[topic] = resource
	}
	items := make([]sourcestream.NativeResource, 0, len(seen)+1)
	for _, item := range seen {
		if def.LocalBroker {
			item.Models = []sourcestream.AccessModel{sourcestream.Publish}
		}
		items = append(items, item)
	}
	if def.MQTT.RequestTopic != "" {
		items = append(items, sourcestream.NativeResource{ID: "mqtt-request-reply", Name: def.MQTT.RequestTopic, Models: []sourcestream.AccessModel{sourcestream.RequestReply}, Metadata: map[string]any{"requestTopic": def.MQTT.RequestTopic, "replyTopic": def.MQTT.ReplyTopic, "replyTopicField": def.MQTT.ReplyTopicField, "correlationField": def.MQTT.CorrelationField}})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

// The supervisor owns reconnection. QoS 1/2 messages are acknowledged only
// after the caller has durably accepted them; QoS 0 remains best-effort.
func (r *Runtime) Watch(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, emit func(Input) error) error {
	return r.WatchWithKnownSubscriptions(ctx, id, def, credential, nil, emit)
}

// known contains only this Source's configured/discovered subscription filters.
// It is a reconciliation hint, never an authorization or additional input scope.
func (r *Runtime) WatchWithKnownSubscriptions(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, known []string, emit func(Input) error) error {
	if def.WatchOnce {
		return r.watchWithKnownSubscriptions(ctx, id, def, credential, known, emit)
	}
	if def.Protocol == sourcestream.ModbusTCP && def.ConnectionRole() == sourcestream.ClientRole {
		return r.sharedModbusRanges(ctx, id, def, credential, emit)
	}
	if def.Protocol == sourcestream.USBHID || def.Protocol == sourcestream.TCP || def.Protocol == sourcestream.RTSP {
		return r.sharedSourceWatch(ctx, id, def, credential, known, emit)
	}
	if def.Protocol == sourcestream.MQTT && def.ConnectionRole() != sourcestream.ServerRole && def.MQTT != nil && !def.MQTT.Ephemeral {
		return r.sharedSourceWatch(ctx, id, def, credential, known, emit)
	}
	if def.Protocol == sourcestream.OPCUA && def.ConnectionRole() != sourcestream.ServerRole && def.OPCUA != nil {
		return r.sharedSourceWatch(ctx, id, def, credential, known, emit)
	}
	return r.watchWithKnownSubscriptions(ctx, id, def, credential, known, emit)
}

func (r *Runtime) watchWithKnownSubscriptions(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, known []string, emit func(Input) error) error {
	if def.Protocol == sourcestream.USBHID {
		return watchHID(ctx, def, emit)
	}
	ctx, done, err := r.watchContext(ctx, id, def, credential)
	if err != nil {
		return err
	}
	defer done()
	if def.ConnectionRole() == sourcestream.ServerRole {
		if driver, ok := r.serverDrivers[def.Protocol].(interface {
			WatchWithKnownSubscriptions(context.Context, int64, sourcestream.SourceDefinition, sourcestream.Credential, []string, func(Input) error) error
		}); ok {
			return driver.WatchWithKnownSubscriptions(ctx, id, def, credential, known, emit)
		}
		if driver, ok := r.serverDrivers[def.Protocol].(WatchDriver); ok {
			return driver.Watch(ctx, id, def, credential, emit)
		}
		return sourcestream.ErrUnavailable
	}
	if def.Protocol != sourcestream.MQTT {
		if driver, ok := r.drivers[def.Protocol].(WatchDriver); ok {
			return driver.Watch(ctx, id, def, credential, emit)
		}
		return sourcestream.ErrUnavailable
	}
	if def.MQTT != nil && len(def.MQTT.Subscriptions) > 0 {
		copyOptions := *def.MQTT
		def.MQTT = &copyOptions
		def.MQTT.TopicFilters = nil
		for filter := range def.MQTT.Subscriptions {
			def.MQTT.TopicFilters = append(def.MQTT.TopicFilters, filter)
		}
	}
	if def.MQTT == nil || len(def.MQTT.TopicFilters) == 0 || emit == nil {
		return ErrProtocol
	}
	current := make(map[string]bool, len(def.MQTT.TopicFilters))
	refs := make([]string, 0, len(def.MQTT.TopicFilters))
	for _, filter := range def.MQTT.TopicFilters {
		current[filter] = true
		refs = append(refs, "mqtt:"+filter)
	}
	var sparkDecoder sparkplug.Decoder
	if def.MQTT.PayloadFormat == sparkplug.Format {
		for _, filter := range def.MQTT.TopicFilters {
			if !sparkplug.LifecycleFilter(filter) {
				return ErrProtocol
			}
		}
	}
	scope := sourcestream.StreamDefinition{Model: sourcestream.Publish, NativeResourceRefs: refs}
	failed := make(chan error, 1)
	stopped := make(chan struct{})
	var halted atomic.Bool
	var preparationFailed bool
	fail := func(err error) {
		if !halted.CompareAndSwap(false, true) {
			return
		}
		close(stopped)
		sourcestream.ReportWatchReady(ctx, false)
		select {
		case failed <- err:
		default:
		}
	}
	var queue chan mqttAcceptance
	if !def.MQTT.Ephemeral && sourcestream.DeferredMQTTAcceptanceEnabled(ctx) {
		queue = make(chan mqttAcceptance, mqttAcceptanceWindow)
		done := make(chan struct{})
		acceptCtx, stop := context.WithCancel(ctx)
		defer func() { stop(); <-done }()
		go func() {
			defer close(done)
			if err := acceptMQTTDeliveries(acceptCtx, queue, &halted); err != nil {
				fail(err)
			}
		}()
	}
	enqueue := func(item mqttAcceptance) {
		select {
		case queue <- item:
		case <-ctx.Done():
		case <-stopped:
		}
	}
	handler := func(_ mqtt.Client, message mqtt.Message) {
		if ctx.Err() != nil || halted.Load() || preparationFailed {
			return
		}
		if !scope.MatchesResource("mqtt:" + message.Topic()) {
			// Obsolete queued deliveries must not fill the inflight window or
			// enter UNS. Current-scope deliveries still require durable acceptance.
			if queue != nil {
				enqueue(mqttAcceptance{message: message})
			} else {
				message.Ack()
			}
			return
		}
		if def.LocalBroker && !domainmqtt.LocalBrokerTopic(message.Topic()) {
			message.Ack()
			return
		}
		if len(message.Payload()) > 1024*1024 {
			if queue != nil {
				preparationFailed = true
				enqueue(mqttAcceptance{err: ErrProtocol})
			} else {
				fail(ErrProtocol)
			}
			return
		}
		var data any
		if def.MQTT.PayloadFormat == sparkplug.Format {
			if sparkplug.CommandTopic(message.Topic()) {
				message.Ack()
				return
			}
			event, decodeErr := sparkDecoder.Decode(message.Topic(), message.Payload(), message.Duplicate())
			if decodeErr != nil {
				if queue != nil {
					preparationFailed = true
					enqueue(mqttAcceptance{err: decodeErr})
				} else {
					fail(decodeErr)
				}
				return
			}
			data = event
		} else if json.Unmarshal(message.Payload(), &data) != nil {
			data = string(message.Payload())
		}
		receivedAt := time.Now().UnixMilli()
		if def.MQTT.PacketEnvelope {
			data = map[string]any{"topic": message.Topic(), "payload": data, "payloadBase64": base64.StdEncoding.EncodeToString(message.Payload()), "qos": message.Qos(), "retain": message.Retained(), "duplicate": message.Duplicate(), "receivedAt": receivedAt}
		}
		input := Input{ResourceRef: "mqtt:" + message.Topic(), Data: data, ReceivedAt: receivedAt,
			Message: &sourcestream.SourceMessage{Topic: message.Topic(), QoS: int(message.Qos()), Retain: message.Retained()}}
		if queue == nil {
			if err := emit(input); err != nil {
				fail(err)
				return
			}
			message.Ack()
			return
		}
		item := mqttAcceptance{message: message}
		input.DeferMQTTAcceptance = func(persist func(context.Context) error) { item.persist = persist }
		input.DeferOrderedMQTTAcceptance = func(ordered sourcestream.OrderedMQTTAcceptance) {
			item.ordered = ordered
			item.persist = ordered.Persist
		}
		input.SynchronizeMQTTAcceptance = func() error {
			barrier := make(chan struct{})
			enqueue(mqttAcceptance{barrier: barrier})
			select {
			case <-barrier:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-stopped:
				return ErrProtocol
			}
		}
		item.err = emit(input)
		preparationFailed = item.err != nil
		enqueue(item)
	}
	client, err := connectMQTT(ctx, id, def, credential, true, func(_ mqtt.Client, err error) {
		fail(sourcestream.WithNativeError(errors.Join(ErrProtocol, err), sourcestream.NativeErrorInfo(err)))
	}, handler)
	if err != nil {
		return err
	}
	defer client.Disconnect(100)
	defer sourcestream.ReportWatchReady(ctx, false)
	stale := []string{}
	seen := map[string]bool{}
	for _, filter := range known {
		if filter != "" && !current[filter] && !seen[filter] {
			stale = append(stale, filter)
			seen[filter] = true
		}
	}
	if len(stale) > 0 {
		if err = waitMQTT(ctx, client.Unsubscribe(stale...)); err != nil {
			return err
		}
	}
	for _, filter := range def.MQTT.TopicFilters {
		// A single default callback also avoids duplicate emits for overlapping
		// filters; no callback registration gap exists after Connect.
		qos := byte(def.MQTT.QoS)
		if value, exists := def.MQTT.Subscriptions[filter]; exists {
			qos = value
		}
		token := client.Subscribe(filter, qos, nil)
		err = waitMQTT(ctx, token)
		if err != nil {
			return err
		}
		// Paho completes a SUBACK token without setting Error even when the
		// Broker returns 0x80. A rejected/downgraded subscription is not ready.
		result, ok := token.(*mqtt.SubscribeToken)
		if !ok {
			return mqttSubscriptionError("MQTT_SUBSCRIBE_INVALID", "MQTT broker returned an invalid subscription acknowledgement")
		}
		granted, exists := result.Result()[filter]
		switch {
		case granted == 0x80:
			return mqttSubscriptionError("MQTT_SUBSCRIBE_REFUSED", "MQTT broker refused the requested topic subscription")
		case !exists || granted > qos:
			return mqttSubscriptionError("MQTT_SUBSCRIBE_INVALID", "MQTT broker returned an invalid subscription acknowledgement")
		case granted < qos:
			return mqttSubscriptionError("MQTT_SUBSCRIBE_QOS_DOWNGRADED", "MQTT broker granted a lower QoS than the configured subscription requires")
		}
	}
	if halted.Load() {
		// A persistent session may deliver pending input during SUBSCRIBE.
		// Preserve its durable-ingress error, rather than relabeling it as
		// a handshake failure when refusing readiness.
		select {
		case err := <-failed:
			return err
		default:
			return ErrProtocol
		}
	}
	if !client.IsConnectionOpen() {
		return ErrProtocol
	}
	sourcestream.ReportWatchReady(ctx, true)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-failed:
		return err
	}
}

func mqttSubscriptionError(code, message string) error {
	return sourcestream.WithNativeError(ErrProtocol, &sourcestream.NativeErrorDetail{Code: code, Message: message})
}

const mqttAcceptanceWindow = 1024

type mqttAcceptance struct {
	message mqtt.Message
	persist func(context.Context) error
	ordered sourcestream.OrderedMQTTAcceptance
	err     error
	barrier chan struct{}
}

func acceptMQTTDeliveries(ctx context.Context, queue <-chan mqttAcceptance, halted *atomic.Bool) error {
	var items [mqttAcceptanceWindow]mqttAcceptance
	for ctx.Err() == nil && !halted.Load() {
		select {
		case <-ctx.Done():
			return nil
		case items[0] = <-queue:
		}
		count := 1
		if items[0].ordered.Start != nil {
			// Bound the coalescing delay at low traffic and the number of
			// outstanding writes at high traffic.
			timer := time.NewTimer(250 * time.Microsecond)
		collect:
			for count < len(items) && items[count-1].ordered.Start != nil {
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil
				case <-timer.C:
					break collect
				case items[count] = <-queue:
					count++
				}
			}
			timer.Stop()
		}
		if err := acceptMQTTWindow(ctx, items[:count], halted); err != nil {
			return err
		}
		clear(items[:count])
	}
	return nil
}

func acceptMQTTWindow(ctx context.Context, items []mqttAcceptance, halted *atomic.Bool) error {
	var pending [mqttAcceptanceWindow]func(context.Context) error
	previousID := ""
	if len(items) > 1 {
		for i, item := range items {
			if item.err != nil || item.ordered.Start == nil || ctx.Err() != nil || halted.Load() {
				break
			}
			await, err := item.ordered.Start(ctx, previousID)
			if err != nil || await == nil {
				break
			}
			pending[i] = await
			previousID = item.ordered.ID
		}
	}
	retryInOrder := false
	for i, item := range items {
		if ctx.Err() != nil || halted.Load() {
			return nil
		}
		if item.err != nil {
			return item.err
		}
		if pending[i] != nil && !retryInOrder {
			retryInOrder = pending[i](ctx) != nil
			if !retryInOrder {
				item.persist = nil
			}
		}
		if item.persist != nil {
			if err := item.persist(ctx); err != nil {
				return err
			}
		}
		if ctx.Err() != nil || halted.Load() {
			return nil
		}
		if item.barrier != nil {
			close(item.barrier)
		} else {
			item.message.Ack()
		}
	}
	return nil
}

func mqttResource(topic string, observed bool) sourcestream.NativeResource {
	return sourcestream.NativeResource{ID: "mqtt:" + topic, Name: topic, Models: []sourcestream.AccessModel{sourcestream.Publish, sourcestream.Subscribe}, Metadata: map[string]any{"topic": topic, "observed": observed}}
}
func (r *Runtime) Invoke(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, ref string, input any) (any, error) {
	if def.LocalBroker && (def.Protocol != sourcestream.MQTT || ref != "mqtt:"+def.LocalBrokerPublishTopic || !domainmqtt.LocalBrokerPublishTopic(def.LocalBrokerPublishTopic)) {
		return nil, sourcestream.ErrForbidden
	}
	if r.isClosed() {
		return nil, sourcestream.ErrUnavailable
	}
	if def.ConnectionRole() == sourcestream.ServerRole {
		if driver := r.serverDrivers[def.Protocol]; driver != nil {
			return driver.Invoke(ctx, id, def, credential, ref, input)
		}
		return nil, sourcestream.ErrUnavailable
	}
	switch def.Protocol {
	case sourcestream.MQTT:
		if def.MQTT != nil && def.MQTT.AsyncPublish && strings.HasPrefix(ref, "mqtt:") {
			return r.enqueueMQTT(ctx, id, def, credential, ref, input)
		}
		if def.MQTT != nil && def.MQTT.DeviceIdentity && strings.HasPrefix(ref, "mqtt:") {
			key, err := sourceConnectionKey(ctx, id, def, credential)
			if err != nil {
				return nil, err
			}
			if registered, ok := mqttWatchPublishers.Load(key); ok {
				client := registered.(mqtt.Client)
				if !client.IsConnectionOpen() {
					return nil, sourcestream.ErrUnavailable
				}
				return invokeMQTTClient(ctx, client, def, ref, input)
			}
		}
		return r.withMQTT(ctx, id, def, credential, func(ctx context.Context, client mqtt.Client) (any, error) {
			return invokeMQTTClient(ctx, client, def, ref, input)
		})
	default:
		if driver := r.drivers[def.Protocol]; driver != nil {
			return driver.Invoke(ctx, id, def, credential, ref, input)
		}
		return nil, sourcestream.ErrUnavailable
	}
}
func invokeMQTT(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential, ref string, input any) (any, error) {
	client, err := mqttConnection(ctx, id, def, credential)
	if err != nil {
		return nil, err
	}
	defer client.Disconnect(100)
	return invokeMQTTClient(ctx, client, def, ref, input)
}
func invokeMQTTClient(ctx context.Context, client mqtt.Client, def sourcestream.SourceDefinition, ref string, input any) (any, error) {
	var err error
	if ref == "mqtt-request-reply" {
		if def.MQTT.RequestTopic == "" {
			return nil, ErrProtocol
		}
		raw, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		var data map[string]any
		if json.Unmarshal(raw, &data) != nil || data == nil {
			return nil, ErrProtocol
		}
		correlation := uuid.NewString()
		setCorrelation(data, def.MQTT.CorrelationField, correlation)
		replyTopic := strings.ReplaceAll(def.MQTT.ReplyTopic, "{correlationId}", correlation)
		if def.MQTT.ReplyTopicField != "" {
			setCorrelation(data, def.MQTT.ReplyTopicField, replyTopic)
		}
		responses := make(chan any, 1)
		defer func() { client.Unsubscribe(replyTopic).WaitTimeout(time.Second) }()
		if err = waitMQTT(ctx, client.Subscribe(replyTopic, byte(def.MQTT.QoS), func(_ mqtt.Client, msg mqtt.Message) {
			if len(msg.Payload()) > 1024*1024 {
				return
			}
			var response map[string]any
			if json.Unmarshal(msg.Payload(), &response) == nil && getCorrelation(response, def.MQTT.CorrelationField) == correlation {
				select {
				case responses <- response:
				default:
				}
			}
		})); err != nil {
			return nil, err
		}
		raw, err = json.Marshal(data)
		if err != nil {
			return nil, err
		}
		if err = waitMQTT(ctx, client.Publish(def.MQTT.RequestTopic, byte(def.MQTT.QoS), false, raw)); err != nil {
			return nil, sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnknownResult, err), sourcestream.NativeErrorInfo(err))
		}
		select {
		case response := <-responses:
			return response, nil
		case <-ctx.Done():
			return nil, sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnknownResult, ctx.Err()), sourcestream.NativeErrorInfo(ctx.Err()))
		}
	}
	if !strings.HasPrefix(ref, "mqtt:") || strings.ContainsAny(strings.TrimPrefix(ref, "mqtt:"), "+#") {
		return nil, ErrProtocol
	}
	topic := strings.TrimPrefix(ref, "mqtt:")
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	qos := byte(def.MQTT.QoS)
	if def.MQTT.PayloadFormat == sparkplug.Format {
		if !slices.Contains(def.MQTT.PublishTopics, topic) {
			return nil, ErrProtocol
		}
		raw, err = sparkplug.EncodeCommand(topic, raw, time.Now())
		if err != nil {
			return nil, err
		}
		qos = 0
	}
	if err = waitMQTT(ctx, client.Publish(topic, qos, false, raw)); err != nil {
		return nil, sourcestream.WithNativeError(errors.Join(sourcestream.ErrUnknownResult, err), sourcestream.NativeErrorInfo(err))
	}
	receipt := "broker-accepted"
	if qos == 0 {
		receipt = "transport-written"
	}
	return map[string]any{"receipt": receipt, "deviceExecuted": false, "topic": topic}, nil
}
func setCorrelation(data map[string]any, field, value string) {
	parts := strings.Split(field, ".")
	for _, part := range parts[:len(parts)-1] {
		child, ok := data[part].(map[string]any)
		if !ok {
			child = map[string]any{}
			data[part] = child
		}
		data = child
	}
	data[parts[len(parts)-1]] = value
}
func getCorrelation(data map[string]any, field string) string {
	parts := strings.Split(field, ".")
	for _, part := range parts[:len(parts)-1] {
		child, ok := data[part].(map[string]any)
		if !ok {
			return ""
		}
		data = child
	}
	result, _ := data[parts[len(parts)-1]].(string)
	return result
}
