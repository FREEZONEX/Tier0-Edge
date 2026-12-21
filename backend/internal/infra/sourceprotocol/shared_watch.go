package sourceprotocol

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"backend/internal/domain/sourcestream"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"
)

// 同一连接与采集需求只建立一个协议订阅；生命周期仍由各消费者独立持有。
type sharedWatch struct {
	discoveryID string
	mu          sync.Mutex
	consumers   map[*watchConsumer]struct{}
	cancel      context.CancelFunc
	done        chan struct{}
	err         error
	ready       bool
	closing     bool
}

type watchConsumer struct {
	ctx    context.Context
	emit   func(Input) error
	mu     sync.Mutex
	closed bool
}

func (c *watchConsumer) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func (c *watchConsumer) isClosed() bool {
	c.mu.Lock()
	closed := c.closed || c.ctx.Err() != nil
	c.mu.Unlock()
	return closed
}

func (c *watchConsumer) reportReady(ready bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.ctx.Err() != nil {
		return
	}
	sourcestream.ReportWatchReady(c.ctx, ready)
}

func (c *watchConsumer) deliver(input Input) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.ctx.Err() != nil {
		return false, nil
	}
	if err := c.emit(input); err != nil {
		if c.closed || c.ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Keep contiguous ranges together down to the driver. Local and Fleet
// consumers share identical blocks at the same cadence. Separate blocks
// retain independent watches, with serialized callbacks for this binding.
func (r *Runtime) sharedModbusRanges(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, emit func(Input) error) error {
	if def.Modbus == nil || len(def.Modbus.Ranges) == 0 || emit == nil {
		return ErrProtocol
	}
	lengths := modbusReadLengths(def.Modbus.Ranges, def.Modbus.UnitID)
	if lengths[0] == len(def.Modbus.Ranges) {
		return r.sharedSourceWatch(ctx, id, def, credential, nil, emit)
	}
	group, life := errgroup.WithContext(ctx)
	var callbackMu sync.Mutex
	ready := make(map[int]bool)
	blocks := 0
	for i := 0; i < len(lengths); i += lengths[i] {
		blocks++
	}
	for i := 0; i < len(lengths); i += lengths[i] {
		scoped := def.Connection()
		scoped.Modbus.Ranges = def.Modbus.Ranges[i : i+lengths[i] : i+lengths[i]]
		group.Go(func() error {
			observed := sourcestream.WithWatchObserver(life, func(value bool) {
				callbackMu.Lock()
				defer callbackMu.Unlock()
				allReady := len(ready) == blocks
				if value {
					ready[i] = true
				} else {
					delete(ready, i)
				}
				if now := len(ready) == blocks; now != allReady {
					sourcestream.ReportWatchReady(ctx, now)
				}
			})
			return r.sharedSourceWatch(observed, id, scoped, credential, nil, func(input Input) error {
				callbackMu.Lock()
				defer callbackMu.Unlock()
				return emit(input)
			})
		})
	}
	return group.Wait()
}

func (r *Runtime) sharedSourceWatch(ctx context.Context, id int64, def sourcestream.SourceDefinition, credential sourcestream.Credential, known []string, emit func(Input) error) error {
	connection, err := sourceConnectionKey(ctx, id, def, credential)
	if err != nil || emit == nil {
		return ErrProtocol
	}
	// map 的 JSON 编码稳定排序，统一 topicFilters 与 subscriptions 两种有效输入。
	var acquisition any
	if def.Protocol == sourcestream.ModbusTCP {
		acquisition = def.Modbus
	}
	if def.MQTT != nil {
		acquisition = mqttSubscriptions(def)
	}
	if def.Protocol == sourcestream.OPCUA && def.OPCUA != nil {
		nodes := append([]string(nil), def.OPCUA.NodeIDs...)
		sort.Strings(nodes)
		acquisition = struct {
			Nodes                []string
			SamplingIntervalMs   int
			Discovery            *sourcestream.OPCUADiscoveryRule
			PointIdentity        bool
			PointSchema          bool
			NamespaceURIs        map[string]string
			Method               string
			NamespaceIndexPinned bool
		}{nodes, def.OPCUA.SamplingIntervalMs, def.WatchDiscovery, def.WatchPointIdentity, def.WatchPointSchema, def.WatchNamespaceURIs, def.WatchMethod, def.WatchNamespacePinned}
	}
	raw, err := json.Marshal(acquisition)
	if err != nil {
		return ErrProtocol
	}
	key := connection + fmt.Sprintf(":%x", sha256.Sum256(raw))
	consumer := &watchConsumer{ctx: ctx, emit: emit}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.sharedMu.Lock()
		if r.shared == nil {
			r.shared = make(map[string]*sharedWatch)
		}
		watch := r.shared[key]
		if watch != nil {
			watch.mu.Lock()
			if watch.closing {
				watch.mu.Unlock()
				r.sharedMu.Unlock()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-watch.done:
					continue
				}
			}
			watch.consumers[consumer] = struct{}{}
			ready := watch.ready
			watch.mu.Unlock()
			r.sharedMu.Unlock()
			consumer.reportReady(ready)
		} else {
			if len(r.shared) >= sourcePoolLimit {
				r.sharedMu.Unlock()
				return sourcestream.ErrUnavailable
			}
			life, cancel := context.WithCancel(context.WithoutCancel(ctx))
			watch = &sharedWatch{consumers: map[*watchConsumer]struct{}{consumer: {}}, cancel: cancel, done: make(chan struct{})}
			if def.Protocol == sourcestream.OPCUA && def.WatchDiscovery != nil {
				watch.discoveryID = uuid.NewString()
				life = context.WithValue(life, discoveryIDKey{}, watch.discoveryID)
			}
			r.shared[key] = watch
			r.sharedMu.Unlock()
			go func(w *sharedWatch) {
				observed := sourcestream.WithWatchObserver(life, func(ready bool) {
					w.mu.Lock()
					w.ready = ready
					listeners := make([]*watchConsumer, 0, len(w.consumers))
					for c := range w.consumers {
						listeners = append(listeners, c)
					}
					w.mu.Unlock()
					for _, c := range listeners {
						c.reportReady(ready)
					}
				})
				_, decodedOPCUA := r.drivers[def.Protocol].(*OPCUADriver)
				singleOwner := (def.MQTT != nil && !def.MQTT.PacketEnvelope) ||
					(def.Protocol == sourcestream.OPCUA && def.ConnectionRole() != sourcestream.ServerRole && decodedOPCUA)
				err := r.watchWithKnownSubscriptions(observed, id, def, credential, known, func(input Input) error {
					w.mu.Lock()
					listeners := make([]*watchConsumer, 0, len(w.consumers))
					for c := range w.consumers {
						listeners = append(listeners, c)
					}
					w.mu.Unlock()
					// The NDJSON client driver and plain MQTT decoder allocate a fresh tree
					// for each event. Fan-out still requires independent payloads.
					if singleOwner && len(listeners) == 1 {
						switch input.Data.(type) {
						case map[string]any, []any:
							listener := listeners[0]
							delivered, err := listener.deliver(input)
							if err != nil {
								return err
							}
							if !delivered {
								return context.Canceled
							}
							return nil
						}
					}
					if len(listeners) > 1 && input.SynchronizeMQTTAcceptance != nil {
						if err := input.SynchronizeMQTTAcceptance(); err != nil {
							return err
						}
					}
					// 本地回调仍在协议 ACK 之前完成持久接收，远端缓存回调必须有界且不等待网络。
					accepted := 0
					for _, c := range listeners {
						if c.isClosed() {
							continue
						}
						raw, e := json.Marshal(input)
						if e != nil {
							return e
						}
						var copy Input
						if e = json.Unmarshal(raw, &copy); e != nil {
							return e
						}
						copy.DeliveryContext = input.DeliveryContext
						if len(listeners) == 1 {
							copy.DeferMQTTAcceptance = input.DeferMQTTAcceptance
							copy.DeferOrderedMQTTAcceptance = input.DeferOrderedMQTTAcceptance
						}
						delivered, e := c.deliver(copy)
						if e != nil {
							return e
						}
						if delivered {
							accepted++
						}
					}
					if accepted == 0 {
						return context.Canceled
					}
					return nil
				})
				r.sharedMu.Lock()
				w.mu.Lock()
				w.err = err
				w.closing = true
				delete(r.shared, key)
				w.mu.Unlock()
				close(w.done)
				r.sharedMu.Unlock()
			}(watch)
		}
		if watchID := watch.discoveryID; watchID != "" {
			if driver, ok := r.drivers[sourcestream.OPCUA].(*OPCUADriver); ok {
				defer sourcestream.BindDiscoveryPoints(ctx, driver.discoveryReader(watchID))()
			}
		}
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-watch.done:
			watch.mu.Lock()
			err = watch.err
			watch.mu.Unlock()
		}
		watch.mu.Lock()
		delete(watch.consumers, consumer)
		if len(watch.consumers) == 0 {
			watch.closing = true
			watch.cancel()
		}
		watch.mu.Unlock()
		consumer.close()
		sourcestream.ReportWatchReady(ctx, false)
		return err
	}
}
