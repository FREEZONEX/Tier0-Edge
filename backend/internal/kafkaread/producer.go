package kafkaread

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/twmb/franz-go/pkg/kgo"
	"io"
	"strconv"
	"time"
)

// The resource chooses the exact partition. Keys and header values use base64
// as on reads. A tombstone is distinct from the JSON value null and empty bytes.
func (r Reader) Publish(ctx context.Context, dial Dial, ref string, raw json.RawMessage) (any, error) {
	p, ok := r.Find(ref)
	if !ok || len(raw) == 0 || len(raw) > 1<<20 {
		return nil, errors.New("invalid Kafka publish target or size")
	}
	var in struct {
		Key      []byte             `json:"key"`
		Value    json.RawMessage    `json:"value"`
		Encoding string             `json:"encoding"`
		Headers  []kgo.RecordHeader `json:"headers"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&in) != nil || decoder.Decode(new(any)) != io.EOF || len(in.Headers) > 64 {
		return nil, errors.New("invalid Kafka record")
	}
	for _, h := range in.Headers {
		if h.Key == "" || len(h.Key) > 256 || len(h.Value) > 16384 {
			return nil, errors.New("invalid Kafka header")
		}
	}
	record := &kgo.Record{Topic: p.Topic, Partition: p.Partition, Key: in.Key, Headers: in.Headers}
	switch in.Encoding {
	case "", "json":
		if len(in.Value) == 0 {
			return nil, errors.New("record value required")
		}
		record.Value = in.Value
	case "utf-8", "base64":
		var s *string
		if json.Unmarshal(in.Value, &s) != nil || s == nil {
			return nil, errors.New("expected record string")
		}
		if in.Encoding == "utf-8" {
			record.Value = []byte(*s)
		} else {
			b, e := base64.StdEncoding.Strict().DecodeString(*s)
			if e != nil {
				return nil, e
			}
			record.Value = b
		}
	case "tombstone":
		if in.Key == nil || len(in.Value) != 0 && string(in.Value) != "null" {
			return nil, errors.New("tombstones require a key and null value")
		}
	default:
		return nil, errors.New("invalid Kafka record encoding")
	}
	c, e := r.client(dial, kgo.RecordPartitioner(kgo.ManualPartitioner()), kgo.RequiredAcks(kgo.AllISRAcks()), kgo.ProducerBatchMaxBytes(1<<20), kgo.RecordDeliveryTimeout(10*time.Second))
	if e != nil {
		return nil, e
	}
	defer c.Close()
	ack, e := c.ProduceSync(ctx, record).First()
	if e != nil {
		return nil, e
	}
	if ack.Topic != p.Topic || ack.Partition != p.Partition || ack.Offset < 0 {
		return nil, errors.New("Kafka acknowledgement does not match target")
	}
	return map[string]any{"topic": ack.Topic, "partition": ack.Partition, "offset": strconv.FormatInt(ack.Offset, 10)}, nil
}
