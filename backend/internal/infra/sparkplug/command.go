package sparkplug

import (
	"backend/internal/infra/sparkplug/wire"
	"bytes"
	"encoding/json"
	"errors"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"io"
	"strings"
	"time"
)

func CommandTopic(topic string) bool {
	p := strings.Split(topic, "/")
	if len(p) != 4 && len(p) != 5 || p[0] != "spBv1.0" || len(p) == 4 && p[2] != "NCMD" || len(p) == 5 && p[2] != "DCMD" {
		return false
	}
	for _, part := range p {
		if part == "" || strings.ContainsAny(part, "+#\x00") {
			return false
		}
	}
	return true
}

// EncodeCommand accepts Sparkplug Metric protobuf JSON. The publisher owns the
// command timestamp and never includes a telemetry sequence number.
func EncodeCommand(topic string, raw []byte, now time.Time) ([]byte, error) {
	invalid := errors.New("invalid Sparkplug command metrics")
	if !CommandTopic(topic) || len(raw) > 1<<20 {
		return nil, invalid
	}
	var in struct {
		Metrics []json.RawMessage `json:"metrics"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&in) != nil || d.Decode(new(any)) != io.EOF || len(in.Metrics) == 0 || len(in.Metrics) > 1024 {
		return nil, invalid
	}
	ts := uint64(now.UnixMilli())
	msg := wire.Payload{Timestamp: &ts}
	names := map[string]bool{}
	aliases := map[uint64]bool{}
	for _, v := range in.Metrics {
		m := new(wire.Payload_Metric)
		if (protojson.UnmarshalOptions{RecursionLimit: 32}).Unmarshal(v, m) != nil || m.Datatype == nil || m.GetName() == "" && m.Alias == nil || m.GetIsHistorical() || m.GetIsTransient() {
			return nil, invalid
		}
		if m.Name != nil {
			if m.GetName() == "" || names[m.GetName()] {
				return nil, invalid
			}
			names[m.GetName()] = true
		}
		if m.Alias != nil {
			if aliases[m.GetAlias()] {
				return nil, invalid
			}
			aliases[m.GetAlias()] = true
		}
		if m.Timestamp == nil {
			m.Timestamp = &ts
		}
		if m.GetIsNull() && m.Value != nil {
			return nil, invalid
		}
		if _, err := decodeMetric(m, metricDef{m.GetName(), m.GetDatatype()}); err != nil {
			return nil, err
		}
		switch m.Value.(type) {
		case *wire.Payload_Metric_BytesValue:
			if m.GetDatatype() != 17 && m.GetDatatype() != 18 {
				return nil, invalid
			}
		case *wire.Payload_Metric_DatasetValue:
			if m.GetDatatype() != 16 {
				return nil, invalid
			}
		case *wire.Payload_Metric_TemplateValue:
			if m.GetDatatype() != 19 {
				return nil, invalid
			}
		}
		msg.Metrics = append(msg.Metrics, m)
	}
	return proto.Marshal(&msg)
}
