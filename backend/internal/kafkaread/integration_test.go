package kafkaread

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func TestKafkaRealBroker(t *testing.T) {
	endpoint := os.Getenv("TIER0_KAFKA_FIXTURE")
	if endpoint == "" {
		t.Skip("set TIER0_KAFKA_FIXTURE to a disposable Kafka endpoint")
	}
	topic := os.Getenv("TIER0_KAFKA_TOPIC")
	if topic == "" {
		t.Fatal("set TIER0_KAFKA_TOPIC to a disposable topic with two partitions")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	producer, e := kgo.NewClient(kgo.SeedBrokers(strings.TrimPrefix(endpoint, "kafka://")), kgo.RecordPartitioner(kgo.ManualPartitioner()))
	if e != nil {
		t.Fatal(e)
	}
	defer producer.Close()
	var input []*kgo.Record
	for _, v := range [][]byte{[]byte(`{"code":"0007"}`), {0xff, 0xfe}, nil} {
		input = append(input, &kgo.Record{Topic: topic, Partition: 0, Key: []byte("rec-0007"), Value: v})
	}
	result := producer.ProduceSync(ctx, input...)
	if e = result.FirstErr(); e != nil {
		t.Fatal(e)
	}
	p := Partition{topic, 0}
	r, e := New(endpoint, Options{Partitions: []Partition{p, {topic, 1}}, Group: fmt.Sprintf("tier0-fixture-%d", time.Now().UnixNano())})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.Probe(ctx, nil); e != nil {
		t.Fatal(e)
	}
	start := time.Now()
	page, e := r.Read(ctx, nil, p.Ref(), ReadOptions{Offset: fmt.Sprint(input[0].Offset), Limit: 2})
	if e != nil || len(page.Records) != 2 || page.Records[0].Encoding != "json" || page.Records[1].Encoding != "base64" {
		t.Fatalf("first page %+v: %v", page, e)
	}
	tail, e := r.Read(ctx, nil, p.Ref(), ReadOptions{Cursor: &page.Cursor, Limit: 1})
	if e != nil || len(tail.Records) != 1 || tail.Records[0].Encoding != "tombstone" {
		t.Fatalf("resume %+v: %v", tail, e)
	}
	t.Logf("two pages, 3 records, elapsed=%s", time.Since(start))
	if _, e = r.Read(ctx, nil, (Partition{topic, 1}).Ref(), ReadOptions{Cursor: &page.Cursor}); e == nil {
		t.Fatal("cross-partition cursor accepted")
	}
	if err := producer.ProduceSync(ctx, &kgo.Record{Topic: topic, Partition: 1, Value: []byte("must not be consumed")}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	r, e = r.Select([]string{p.Ref()})
	if e != nil {
		t.Fatal(e)
	}
	a, err := r.GroupFor("stream-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.GroupFor("stream-b")
	if err != nil || a.Options.Group == b.Options.Group {
		t.Fatal("distinct subscriptions share group", err)
	}
	r = a
	refused := errors.New("durable receiver rejected")
	first := ""
	e = r.Consume(ctx, nil, func(_ context.Context, rows []Record) error {
		for _, row := range rows {
			if row.Partition != 0 {
				t.Fatal("read outside declared partition")
			}
		}
		first = rows[0].Offset
		return refused
	})
	if !errors.Is(e, refused) {
		t.Fatalf("rejected delivery: %v", e)
	}
	committed := false
	gctx, stop := context.WithCancel(ctx)
	e = r.Consume(gctx, nil, func(_ context.Context, rows []Record) error {
		if !committed && rows[0].Offset != first {
			return errors.New("unacknowledged batch was skipped")
		}
		committed = true
		time.AfterFunc(500*time.Millisecond, stop)
		return nil
	})
	stop()
	if !committed || !errors.Is(e, context.Canceled) {
		t.Fatalf("replay: %v", e)
	}
}

func TestKafkaSourceFetchWait(t *testing.T) {
	for _, tc := range []struct {
		setting int
		want    time.Duration
	}{{0, 200 * time.Millisecond}, {10, 10 * time.Millisecond}, {30000, 30 * time.Second}, {9, 0}, {30001, 0}} {
		reader, err := New("kafka://localhost:9092", Options{FetchMaxWaitMs: tc.setting, Partitions: []Partition{{Topic: "events"}}})
		if tc.want == 0 {
			if err == nil {
				t.Errorf("accepted fetch wait %d", tc.setting)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		c, err := reader.client(nil)
		if err != nil {
			t.Fatal(err)
		}
		actual := c.OptValue(kgo.FetchMaxWait)
		c.Close()
		if actual != tc.want {
			t.Errorf("fetch wait %d: got %v, want %v", tc.setting, actual, tc.want)
		}
	}
}
