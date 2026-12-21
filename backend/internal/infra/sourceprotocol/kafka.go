package sourceprotocol

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/kafkaread"
)

type KafkaDriver struct{}

func kafkaReader(def sourcestream.RuntimeSource) (kafkaread.Reader, error) {
	if def.Kafka == nil {
		return kafkaread.Reader{}, ErrProtocol
	}
	return kafkaread.New(def.Endpoint, *def.Kafka)
}
func (KafkaDriver) Probe(ctx context.Context, _ int64, def sourcestream.RuntimeSource, _ sourcestream.Credential) error {
	r, e := kafkaReader(def)
	if e != nil {
		return e
	}
	return r.Probe(ctx, nil)
}
func (KafkaDriver) Discover(_ context.Context, _ int64, def sourcestream.RuntimeSource, _ sourcestream.Credential, _ string) ([]sourcestream.NativeResource, error) {
	r, e := kafkaReader(def)
	if e != nil {
		return nil, e
	}
	var entries []sourcestream.NativeResource
	for _, p := range r.Options.Partitions {
		entries = append(entries, sourcestream.NativeResource{ID: p.Ref(), Name: p.Ref(), Models: []sourcestream.AccessModel{sourcestream.Publish, sourcestream.Subscribe}, Metadata: map[string]any{"topic": p.Topic, "partition": p.Partition, "readOnly": false}})
	}
	return entries, nil
}
func (KafkaDriver) Invoke(ctx context.Context, _ int64, def sourcestream.RuntimeSource, _ sourcestream.Credential, ref string, input any) (any, error) {
	r, e := kafkaReader(def)
	if e != nil {
		return nil, e
	}
	if command, ok := input.(map[string]any); ok && command["operation"] == "publish" {
		raw, e := json.Marshal(command["record"])
		if e != nil {
			return nil, e
		}
		return r.Publish(ctx, nil, ref, raw)
	}
	raw, e := json.Marshal(input)
	if e != nil {
		return nil, e
	}
	if input == nil {
		raw = nil
	}
	o, e := kafkaread.ParseOptions(raw)
	if e != nil {
		return nil, e
	}
	return r.Read(ctx, nil, ref, o)
}
func (KafkaDriver) Watch(ctx context.Context, sourceID int64, def sourcestream.RuntimeSource, _ sourcestream.Credential, emit func(Input) error) error {
	r, e := kafkaReader(def)
	if e != nil {
		return e
	}
	if emit == nil {
		return errors.New("Kafka Stream receiver required")
	}
	r, e = r.GroupFor(strconv.FormatInt(sourceID, 10))
	if e != nil {
		return e
	}
	return r.ConsumeWithAssignment(ctx, nil, func(_ context.Context, records []kafkaread.Record) error {
		for _, record := range records {
			ref := (kafkaread.Partition{Topic: record.Topic, Partition: record.Partition}).Ref()
			if err := emit(Input{ResourceRef: ref, ReceivedAt: time.Now().UnixMilli(), Data: record}); err != nil {
				return err
			}
		}
		return nil
	}, func(ready bool) { sourcestream.ReportWatchReady(ctx, ready) })
}
