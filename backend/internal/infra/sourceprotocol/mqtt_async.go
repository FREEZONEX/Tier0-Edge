package sourceprotocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"
	"backend/internal/infra/loglimit"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/zeromicro/go-zero/core/logx"
)

const mqttAsyncMaxMessages = 65536
const mqttAsyncMaxBytes = 128 << 20
const mqttAsyncInFlight = 256

var mqttAsyncFailures = loglimit.New("source_stream.mqtt_async_publish")

type mqttAsyncMessage struct {
	topic string
	data  []byte
	size  int
}

type mqttAsyncCompletion struct {
	message mqttAsyncMessage
	token   mqtt.Token
	err     error
}

type mqttAsyncPublisher struct {
	id         int64
	revision   int64
	key        string
	ctx        context.Context
	cancel     context.CancelFunc
	definition sourcestream.RuntimeSource
	credential sourcestream.Credential
	queue      chan mqttAsyncMessage
	pending    int
	accepted   atomic.Uint64
	written    atomic.Uint64
	failed     atomic.Uint64
	rejected   atomic.Uint64
}

type mqttAsyncRegistry struct {
	mu     sync.Mutex
	items  map[int64]*mqttAsyncPublisher
	bytes  int
	closed bool
}

func freezeAsyncMQTTInputs(def sourcestream.RuntimeSource, credential sourcestream.Credential) (sourcestream.RuntimeSource, sourcestream.Credential) {
	options := *def.MQTT
	options.TopicFilters = slices.Clone(options.TopicFilters)
	options.PublishTopics = slices.Clone(options.PublishTopics)
	options.ServerSubscribeTopics = slices.Clone(options.ServerSubscribeTopics)
	options.Subscriptions = maps.Clone(options.Subscriptions)
	if options.KeepAliveSeconds != nil {
		seconds := *options.KeepAliveSeconds
		options.KeepAliveSeconds = &seconds
	}
	def.MQTT = &options
	def.Industrial = bytes.Clone(def.Industrial)
	if def.Extensions != nil {
		extensions := make(map[string]json.RawMessage, len(def.Extensions))
		for key, value := range def.Extensions {
			extensions[key] = bytes.Clone(value)
		}
		def.Extensions = extensions
	}
	credential.Values = maps.Clone(credential.Values)
	if credential.OAuth != nil {
		oauth := *credential.OAuth
		if oauth.Pending != nil {
			pending := *oauth.Pending
			oauth.Pending = &pending
		}
		credential.OAuth = &oauth
	}
	return def, credential
}

func (r *Runtime) enqueueMQTT(ctx context.Context, id int64, def sourcestream.RuntimeSource, credential sourcestream.Credential, ref string, input any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id <= 0 || def.LocalBroker || def.MQTT == nil || def.MQTT.QoS != 0 || def.MQTT.DeviceIdentity || def.ConnectionRole() != sourcestream.ClientRole {
		return nil, ErrProtocol
	}
	if len(ref) <= len("mqtt:") || ref[:len("mqtt:")] != "mqtt:" {
		return nil, ErrProtocol
	}
	topic := ref[len("mqtt:"):]
	if topic == "" || len(topic) > 65535 || !utf8.ValidString(topic) || strings.ContainsAny(topic, "+#\x00") {
		return nil, ErrProtocol
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	key, err := sourceConnectionKey(ctx, id, def, credential)
	if err != nil {
		return nil, err
	}
	registry := &r.asyncMQTT
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.closed || ctx.Err() != nil {
		return nil, sourcestream.ErrUnavailable
	}
	if registry.items == nil {
		registry.items = make(map[int64]*mqttAsyncPublisher)
	}
	publisher := registry.items[id]
	revision := connectionConfigRevision(ctx)
	if publisher != nil && publisher.revision > 0 && revision > 0 && revision < publisher.revision {
		publisher.rejected.Add(1)
		return nil, sourcestream.ErrUnavailable
	}
	if publisher != nil && publisher.key != key {
		publisher.cancel()
		delete(registry.items, id)
		publisher = nil
	}
	if publisher == nil {
		if len(registry.items) >= sourcePoolLimit {
			return nil, sourcestream.ErrUnavailable
		}
		life, cancel := context.WithCancel(context.Background())
		frozen, frozenCredential := freezeAsyncMQTTInputs(def, credential)
		publisher = &mqttAsyncPublisher{id: id, revision: connectionConfigRevision(ctx), key: key, ctx: life, cancel: cancel, definition: frozen, credential: frozenCredential, queue: make(chan mqttAsyncMessage, mqttAsyncMaxMessages)}
		registry.items[id] = publisher
		go r.runAsyncMQTT(publisher)
	}
	size := len(raw) + len(topic)
	if publisher.pending >= mqttAsyncMaxMessages || size > mqttAsyncMaxBytes-registry.bytes {
		publisher.rejected.Add(1)
		mqttAsyncFailures.Errorf(ctx, "MQTT asynchronous publication buffer full for Source %d", id)
		return map[string]any{"receipt": "dropped", "reason": "buffer-full", "deviceExecuted": false, "topic": topic}, nil
	}
	message := mqttAsyncMessage{topic: topic, data: raw, size: size}
	select {
	case publisher.queue <- message:
		publisher.pending++
		registry.bytes += size
		publisher.accepted.Add(1)
		return map[string]any{"receipt": "accepted", "deviceExecuted": false, "topic": topic}, nil
	default:
		publisher.rejected.Add(1)
		mqttAsyncFailures.Errorf(ctx, "MQTT asynchronous publication buffer full for Source %d", id)
		return map[string]any{"receipt": "dropped", "reason": "buffer-full", "deviceExecuted": false, "topic": topic}, nil
	}
}

func mqttAsyncFailureKind(err error) string {
	var network net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, mqtt.ErrNotConnected), errors.Is(err, io.EOF):
		return "disconnected"
	case errors.Is(err, sourcestream.ErrCredential):
		return "credential"
	case errors.Is(err, sourcestream.ErrUnavailable):
		return "unavailable"
	case errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &network):
		return "network"
	default:
		return "other"
	}
}

func (r *Runtime) finishAsyncMQTT(p *mqttAsyncPublisher, message mqttAsyncMessage, err error) {
	registry := &r.asyncMQTT
	registry.mu.Lock()
	publisherCount := p.pending
	if publisherCount > 0 {
		p.pending--
		registry.bytes -= message.size
	}
	registry.mu.Unlock()
	if err != nil {
		p.failed.Add(1)
		mqttAsyncFailures.Errorf(context.Background(), "MQTT asynchronous publication failed for Source %d: %s", p.id, mqttAsyncFailureKind(err))
	} else {
		p.written.Add(1)
	}
}

func (r *Runtime) runAsyncMQTT(p *mqttAsyncPublisher) {
	completions := make(chan mqttAsyncCompletion, mqttAsyncInFlight)
	permits := make(chan struct{}, mqttAsyncInFlight)
	var workers sync.WaitGroup
	for i := 0; i < 8; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for completion := range completions {
				err := completion.err
				if err == nil {
					select {
					case <-completion.token.Done():
						err = completion.token.Error()
					case <-p.ctx.Done():
						err = p.ctx.Err()
					}
				}
				r.finishAsyncMQTT(p, completion.message, err)
				<-permits
			}
		}()
	}
	defer func() {
		close(completions)
		workers.Wait()
		r.logAsyncMQTT(p)
	}()
	defer func() {
		for {
			select {
			case message := <-p.queue:
				r.finishAsyncMQTT(p, message, sourcestream.ErrUnavailable)
			default:
				return
			}
		}
	}()
	idle := time.NewTimer(sourcePoolIdle)
	defer idle.Stop()
	report := time.NewTicker(time.Minute)
	defer report.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case permits <- struct{}{}:
		}
		var message mqttAsyncMessage
		select {
		case <-p.ctx.Done():
			<-permits
			return
		case <-report.C:
			<-permits
			r.logAsyncMQTT(p)
			continue
		case <-idle.C:
			<-permits
			if r.retireIdleAsyncMQTT(p) {
				return
			}
			idle.Reset(sourcePoolIdle)
			continue
		case message = <-p.queue:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(sourcePoolIdle)
		}
		value, err := r.withMQTT(WithSourceRevision(p.ctx, p.revision), p.id, p.definition, p.credential, func(ctx context.Context, client mqtt.Client) (any, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return client.Publish(message.topic, 0, false, message.data), nil
		})
		completion := mqttAsyncCompletion{message: message, err: err}
		if err == nil {
			completion.token = value.(mqtt.Token)
		}
		completions <- completion
	}
}

func (r *Runtime) logAsyncMQTT(p *mqttAsyncPublisher) {
	r.asyncMQTT.mu.Lock()
	pending := p.pending
	r.asyncMQTT.mu.Unlock()
	logx.Infow("MQTT asynchronous publication summary", logx.Field("source_id", p.id), logx.Field("accepted", p.accepted.Load()), logx.Field("written", p.written.Load()), logx.Field("failed", p.failed.Load()), logx.Field("rejected", p.rejected.Load()), logx.Field("pending", pending))
}

func (r *Runtime) retireIdleAsyncMQTT(p *mqttAsyncPublisher) bool {
	registry := &r.asyncMQTT
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.items[p.id] != p || p.pending != 0 {
		return false
	}
	delete(registry.items, p.id)
	p.cancel()
	return true
}

func (r *Runtime) releaseAsyncMQTT(id int64) {
	registry := &r.asyncMQTT
	registry.mu.Lock()
	publisher := registry.items[id]
	delete(registry.items, id)
	if publisher != nil {
		publisher.cancel()
	}
	registry.mu.Unlock()
}

func (r *Runtime) closeAsyncMQTT() {
	registry := &r.asyncMQTT
	registry.mu.Lock()
	registry.closed = true
	for id, publisher := range registry.items {
		publisher.cancel()
		delete(registry.items, id)
	}
	registry.mu.Unlock()
}
