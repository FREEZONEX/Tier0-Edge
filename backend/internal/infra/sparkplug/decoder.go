// Package sparkplug resolves Sparkplug B birth certificates and data aliases for one MQTT subscription.
package sparkplug

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"backend/internal/infra/sparkplug/wire"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const Format = "sparkplug-b"

type Metric struct {
	Name       string          `json:"name"`
	Alias      string          `json:"alias,omitempty"`
	Type       uint32          `json:"datatype"`
	Timestamp  string          `json:"timestamp,omitempty"`
	Value      any             `json:"value"`
	Null       bool            `json:"isNull,omitempty"`
	Historical bool            `json:"isHistorical,omitempty"`
	Transient  bool            `json:"isTransient,omitempty"`
	Properties json.RawMessage `json:"properties,omitempty"`
	Metadata   json.RawMessage `json:"metadata,omitempty"`
}
type Event struct {
	Group     string   `json:"group"`
	Node      string   `json:"node"`
	Device    string   `json:"device,omitempty"`
	Kind      string   `json:"kind"`
	State     string   `json:"state"`
	Seq       *uint64  `json:"seq,omitempty"`
	Timestamp string   `json:"timestamp,omitempty"`
	Metrics   []Metric `json:"metrics,omitempty"`
}
type metricDef struct {
	name string
	typ  uint32
}
type node struct {
	seq     uint64
	birthID uint64
	devices map[string]map[string]metricDef
	aliases int
	last    [32]byte
}
type Decoder struct {
	mu      sync.Mutex
	nodes   map[string]*node
	aliases int
}

// A Stream receiving only DDATA would miss the certificates that define its aliases.
func LifecycleFilter(filter string) bool {
	p := strings.Split(filter, "/")
	return (len(p) == 3 && p[2] == "#" || len(p) == 5 && p[2] == "+" && p[3] != "" && p[4] == "#") && p[0] == "spBv1.0" && p[1] != ""
}

func (d *Decoder) remove(key string) {
	if n := d.nodes[key]; n != nil {
		d.aliases -= n.aliases
		delete(d.nodes, key)
	}
}
func decimal(n uint64) string { return strconv.FormatUint(n, 10) }
func bdSeq(p *wire.Payload) (uint64, bool) {
	for _, m := range p.Metrics {
		if m.GetName() == "bdSeq" {
			v, ok := m.Value.(*wire.Payload_Metric_LongValue)
			if ok && v.LongValue <= 255 {
				return v.LongValue, true
			}
		}
	}
	return 0, false
}
func (d *Decoder) Decode(topic string, raw []byte, dup bool) (Event, error) {
	parts := strings.Split(topic, "/")
	if len(parts) < 4 || len(parts) > 5 || parts[0] != "spBv1.0" || parts[1] == "" || parts[3] == "" {
		return Event{}, errors.New("invalid Sparkplug topic")
	}
	event := Event{Group: parts[1], Node: parts[3], Kind: parts[2]}
	if len(parts) == 5 {
		event.Device = parts[4]
		if event.Device == "" {
			return Event{}, errors.New("empty Sparkplug device")
		}
	}
	switch event.Kind {
	case "NBIRTH", "NDEATH", "NDATA", "NCMD":
		if event.Device != "" {
			return Event{}, errors.New("node message contains a device")
		}
	case "DBIRTH", "DDEATH", "DDATA", "DCMD":
		if event.Device == "" {
			return Event{}, errors.New("device message requires a device")
		}
	default:
		return Event{}, errors.New("unknown Sparkplug message type")
	}
	if event.Kind == "NCMD" || event.Kind == "DCMD" {
		event.State = "command"
		return event, nil
	}
	if len(raw) == 0 || len(raw) > 1<<20 {
		return Event{}, errors.New("invalid Sparkplug payload size")
	}
	var p wire.Payload
	if e := (proto.UnmarshalOptions{RecursionLimit: 48}).Unmarshal(raw, &p); e != nil {
		return Event{}, e
	}
	if len(p.Metrics) > 4096 || len(p.Body) > 0 {
		return Event{}, errors.New("unsupported Sparkplug metric count or body encoding")
	}
	if p.Timestamp != nil {
		event.Timestamp = decimal(*p.Timestamp)
	}
	if p.Seq != nil {
		x := *p.Seq
		if x > 255 {
			return Event{}, errors.New("invalid Sparkplug sequence")
		}
		event.Seq = &x
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nodes == nil {
		d.nodes = map[string]*node{}
	}
	key := event.Group + "/" + event.Node
	n := d.nodes[key]
	if event.Kind == "NDEATH" {
		id, ok := bdSeq(&p)
		if !ok {
			return Event{}, errors.New("NDEATH requires bdSeq")
		}
		if n == nil || n.birthID != id {
			event.State = "stale-death"
			return event, nil
		}
		d.remove(key)
		event.State = "offline"
		return event, nil
	}
	if p.Seq == nil {
		return Event{}, errors.New("missing Sparkplug sequence")
	}
	hash := sha256.Sum256(raw)
	duplicate := dup && n != nil && n.seq == *p.Seq && n.last == hash
	birth := event.Kind == "NBIRTH" || event.Kind == "DBIRTH"
	if event.Kind == "NBIRTH" {
		id, ok := bdSeq(&p)
		if !ok || *p.Seq != 0 {
			return Event{}, errors.New("NBIRTH requires sequence zero and bdSeq")
		}
		if !duplicate {
			if n == nil && len(d.nodes) >= 256 {
				return Event{}, errors.New("Sparkplug node limit reached")
			}
			n = &node{birthID: id, devices: map[string]map[string]metricDef{}}
		}
	}
	if n == nil || event.Kind != "NBIRTH" && !duplicate && *p.Seq != (n.seq+1)%256 {
		d.remove(key)
		event.State = "needs-rebirth"
		return event, nil
	}
	if event.Kind == "DDEATH" {
		count := len(n.devices[event.Device])
		delete(n.devices, event.Device)
		n.aliases -= count
		d.aliases -= count
		n.seq = *p.Seq
		n.last = hash
		event.State = "offline"
		return event, nil
	}
	definitions := n.devices[event.Device]
	if !birth && definitions == nil {
		d.remove(key)
		event.State = "needs-rebirth"
		return event, nil
	}
	if birth {
		definitions = make(map[string]metricDef, len(p.Metrics))
	}
	names := map[string]bool{}
	for _, rawMetric := range p.Metrics {
		if rawMetric == nil {
			return Event{}, errors.New("empty Sparkplug metric")
		}
		metricKey := "name:" + rawMetric.GetName()
		if rawMetric.Alias != nil {
			metricKey = "alias:" + decimal(rawMetric.GetAlias())
		} else if rawMetric.GetName() == "" {
			return Event{}, errors.New("metric needs a name or alias")
		}
		def, ok := definitions[metricKey]
		if birth {
			if ok || rawMetric.GetName() == "" || rawMetric.Datatype == nil || names[rawMetric.GetName()] {
				return Event{}, errors.New("invalid Sparkplug birth metric")
			}
			def = metricDef{rawMetric.GetName(), rawMetric.GetDatatype()}
			definitions[metricKey] = def
			definitions["name:"+def.name] = def
			names[def.name] = true
		} else if !ok || rawMetric.Name != nil && rawMetric.GetName() != def.name || rawMetric.Datatype != nil && rawMetric.GetDatatype() != def.typ {
			d.remove(key)
			event.State = "needs-rebirth"
			event.Metrics = nil
			return event, nil
		}
		m, err := decodeMetric(rawMetric, def)
		if err != nil {
			return Event{}, err
		}
		event.Metrics = append(event.Metrics, m)
	}
	if birth && !duplicate {
		if event.Kind == "NBIRTH" {
			d.remove(key)
		}
		delta := len(definitions) - len(n.devices[event.Device])
		if d.aliases+delta > 65536 || len(n.devices) >= 1024 && n.devices[event.Device] == nil {
			return Event{}, errors.New("Sparkplug birth catalog limit reached")
		}
		n.devices[event.Device] = definitions
		n.aliases += delta
		d.aliases += delta
		d.nodes[key] = n
	}
	n.seq = *p.Seq
	n.last = hash
	if birth {
		event.State = "online"
	} else {
		event.State = "data"
	}
	return event, nil
}
func decodeMetric(m *wire.Payload_Metric, d metricDef) (Metric, error) {
	r := Metric{Name: d.name, Type: d.typ, Null: m.GetIsNull(), Historical: m.GetIsHistorical(), Transient: m.GetIsTransient()}
	if m.Alias != nil {
		r.Alias = decimal(*m.Alias)
	}
	if m.Timestamp != nil {
		r.Timestamp = decimal(*m.Timestamp)
	}
	var err error
	if m.Properties != nil {
		r.Properties, err = protojson.Marshal(m.Properties)
		if err != nil {
			return r, err
		}
	}
	if m.Metadata != nil {
		r.Metadata, err = protojson.Marshal(m.Metadata)
		if err != nil {
			return r, err
		}
	}
	if r.Null {
		return r, nil
	}
	switch v := m.Value.(type) {
	case *wire.Payload_Metric_IntValue:
		switch d.typ {
		case 1:
			r.Value = int8(v.IntValue)
		case 2:
			r.Value = int16(v.IntValue)
		case 3:
			r.Value = int32(v.IntValue)
		case 5:
			r.Value = uint8(v.IntValue)
		case 6:
			r.Value = uint16(v.IntValue)
		case 7:
			r.Value = v.IntValue
		default:
			return r, errors.New("unexpected int metric type")
		}
	case *wire.Payload_Metric_LongValue:
		switch d.typ {
		case 4:
			r.Value = strconv.FormatInt(int64(v.LongValue), 10)
		case 8, 13:
			r.Value = decimal(v.LongValue)
		default:
			return r, errors.New("unexpected long metric type")
		}
	case *wire.Payload_Metric_FloatValue:
		if d.typ != 9 {
			return r, errors.New("unexpected float type")
		}
		r.Value = number(float64(v.FloatValue))
	case *wire.Payload_Metric_DoubleValue:
		if d.typ != 10 {
			return r, errors.New("unexpected double type")
		}
		r.Value = number(v.DoubleValue)
	case *wire.Payload_Metric_BooleanValue:
		if d.typ != 11 {
			return r, errors.New("unexpected boolean type")
		}
		r.Value = v.BooleanValue
	case *wire.Payload_Metric_StringValue:
		if d.typ != 12 && d.typ != 14 && d.typ != 15 {
			return r, errors.New("unexpected string type")
		}
		r.Value = v.StringValue
	case *wire.Payload_Metric_BytesValue:
		r.Value = v.BytesValue
	case *wire.Payload_Metric_DatasetValue:
		r.Value, err = rawProto(v.DatasetValue)
	case *wire.Payload_Metric_TemplateValue:
		r.Value, err = rawProto(v.TemplateValue)
	default:
		return r, fmt.Errorf("missing or unsupported Sparkplug value for %q", d.name)
	}
	return r, err
}
func rawProto(m proto.Message) (json.RawMessage, error) { return protojson.Marshal(m) }
func number(v float64) any {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	}
	return v
}
