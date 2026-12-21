// Package kafkaread reads configured Kafka topic partitions and keeps commits under the Stream's control.
package kafkaread

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

const Protocol = "kafka"

var topicName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,248}$`)

type Partition struct {
	Topic     string `json:"topic"`
	Partition int32  `json:"partition"`
}

func (p Partition) Ref() string { return fmt.Sprintf("kafka:%s:%d", p.Topic, p.Partition) }

type Options struct {
	FetchMaxWaitMs int         `json:"fetchMaxWaitMs,omitempty"`
	Partitions     []Partition `json:"partitions"`
	Group          string      `json:"group,omitempty"`
}
type Reader struct {
	Endpoint string
	Options  Options
}

func New(endpoint string, options Options) (Reader, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "kafka" && u.Scheme != "kafkas" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || u.Opaque != "" || u.Hostname() == "" {
		return Reader{}, errors.New("expected kafka[s]://host:port")
	}
	_, port, e := net.SplitHostPort(u.Host)
	n, e2 := strconv.Atoi(port)
	if e != nil || e2 != nil || n < 1 || n > 65535 {
		return Reader{}, errors.New("invalid Kafka port")
	}
	if options.FetchMaxWaitMs != 0 && (options.FetchMaxWaitMs < 10 || options.FetchMaxWaitMs > 30000) {
		return Reader{}, errors.New("invalid Kafka fetch wait")
	}
	if len(options.Partitions) < 1 || len(options.Partitions) > 128 || options.Group != "" && !topicName.MatchString(options.Group) {
		return Reader{}, errors.New("invalid Kafka partitions or group")
	}
	seen := map[Partition]bool{}
	for _, p := range options.Partitions {
		if !topicName.MatchString(p.Topic) || p.Partition < 0 || seen[p] {
			return Reader{}, errors.New("invalid or duplicate Kafka partition")
		}
		seen[p] = true
	}
	return Reader{endpoint, options}, nil
}
func (r Reader) Find(ref string) (Partition, bool) {
	for _, p := range r.Options.Partitions {
		if p.Ref() == ref {
			return p, true
		}
	}
	return Partition{}, false
}

// Select restricts a stored Source to the exact resources in a published Stream.
func (r Reader) Select(refs []string) (Reader, error) {
	if len(refs) == 0 || len(refs) > len(r.Options.Partitions) {
		return Reader{}, errors.New("invalid Kafka resource selection")
	}
	selected := make([]Partition, 0, len(refs))
	for _, ref := range refs {
		p, ok := r.Find(ref)
		if !ok || slices.Contains(selected, p) {
			return Reader{}, errors.New("undeclared or duplicate Kafka partition")
		}
		selected = append(selected, p)
	}
	r.Options.Partitions = selected
	return r, nil
}

// GroupFor keeps independent logical subscriptions from stealing each other's partitions.
func (r Reader) GroupFor(identity string) (Reader, error) {
	if r.Options.Group == "" || identity == "" {
		return Reader{}, errors.New("Kafka consumer group and subscription identity required")
	}
	digest := sha256.Sum256([]byte(r.Options.Group + "\x00" + identity))
	prefix := r.Options.Group
	if len(prefix) > 200 {
		prefix = prefix[:200]
	}
	r.Options.Group = fmt.Sprintf("%s-%x", strings.TrimRight(prefix, ".-"), digest[:16])
	return r, nil
}

type Dial func(context.Context, string, string) (net.Conn, error)

func (r Reader) client(dial Dial, opts ...kgo.Opt) (*kgo.Client, error) {
	u, _ := url.Parse(r.Endpoint)
	if dial == nil {
		d := &net.Dialer{Timeout: 5 * time.Second}
		dial = d.DialContext
	}
	if u.Scheme == "kafkas" {
		plain := dial
		dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			c, err := plain(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			secure := tls.Client(c, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host})
			if err = secure.HandshakeContext(ctx); err != nil {
				c.Close()
				return nil, err
			}
			return secure, nil
		}
	}
	wait := 200 * time.Millisecond
	if r.Options.FetchMaxWaitMs > 0 {
		wait = time.Duration(r.Options.FetchMaxWaitMs) * time.Millisecond
	}
	base := []kgo.Opt{kgo.SeedBrokers(u.Host), kgo.Dialer(dial), kgo.ClientID("tier0-source"), kgo.FetchIsolationLevel(kgo.ReadCommitted()), kgo.FetchMaxWait(wait), kgo.FetchMaxBytes(1 << 20), kgo.FetchMaxPartitionBytes(1 << 20)}
	return kgo.NewClient(append(base, opts...)...)
}

type Cursor struct {
	Topic      string `json:"topic"`
	Partition  int32  `json:"partition"`
	NextOffset string `json:"nextOffset"`
}
type ReadOptions struct {
	Offset    string  `json:"offset,omitempty"`
	Cursor    *Cursor `json:"cursor,omitempty"`
	Limit     int     `json:"limit,omitempty"`
	TimeoutMs int     `json:"timeoutMs,omitempty"`
}

func ParseOptions(raw json.RawMessage) (ReadOptions, error) {
	var o ReadOptions
	if len(raw) > 0 {
		if len(raw) > 4096 || raw[0] != '{' {
			return o, errors.New("invalid Kafka read options")
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if e := d.Decode(&o); e != nil {
			return o, e
		}
		if d.Decode(new(any)) != io.EOF {
			return o, errors.New("invalid trailing Kafka options")
		}
	}
	if o.Limit == 0 {
		o.Limit = 100
	}
	if o.Limit < 1 || o.Limit > 256 || o.TimeoutMs < 0 || o.TimeoutMs > 30000 || o.Cursor != nil && o.Offset != "" {
		return o, errors.New("invalid Kafka read bounds")
	}
	return o, nil
}
func offset(ctx context.Context, c *kgo.Client, p Partition, at int64) (int64, error) {
	req := kmsg.NewPtrListOffsetsRequest()
	req.IsolationLevel = 1
	part := kmsg.NewListOffsetsRequestTopicPartition()
	part.Partition = p.Partition
	part.Timestamp = at
	req.Topics = []kmsg.ListOffsetsRequestTopic{{Topic: p.Topic, Partitions: []kmsg.ListOffsetsRequestTopicPartition{part}}}
	resp, err := req.RequestWith(ctx, c)
	if err != nil {
		return 0, err
	}
	for _, t := range resp.Topics {
		for _, v := range t.Partitions {
			if t.Topic == p.Topic && v.Partition == p.Partition {
				if err := kerr.ErrorForCode(v.ErrorCode); err != nil {
					return 0, err
				}
				return v.Offset, nil
			}
		}
	}
	return 0, errors.New("Kafka partition unavailable")
}
func (r Reader) Probe(ctx context.Context, dial Dial) error {
	client, err := r.client(dial)
	if err != nil {
		return err
	}
	defer client.Close()
	for _, p := range r.Options.Partitions {
		if _, err = offset(ctx, client, p, -1); err != nil {
			return err
		}
	}
	return nil
}

type Record struct {
	Topic     string             `json:"topic"`
	Partition int32              `json:"partition"`
	Offset    string             `json:"offset"`
	Timestamp time.Time          `json:"timestamp"`
	Key       []byte             `json:"key"`
	Value     any                `json:"value"`
	Encoding  string             `json:"encoding"`
	Headers   []kgo.RecordHeader `json:"headers,omitempty"`
}

func decode(r *kgo.Record) Record {
	out := Record{Topic: r.Topic, Partition: r.Partition, Offset: strconv.FormatInt(r.Offset, 10), Timestamp: r.Timestamp.UTC(), Key: r.Key, Headers: r.Headers}
	switch {
	case r.Value == nil:
		out.Encoding = "tombstone"
	case json.Valid(r.Value):
		out.Value = json.RawMessage(r.Value)
		out.Encoding = "json"
	case utf8.Valid(r.Value):
		out.Value = string(r.Value)
		out.Encoding = "utf-8"
	default:
		out.Value = base64.StdEncoding.EncodeToString(r.Value)
		out.Encoding = "base64"
	}
	return out
}

type Page struct {
	Records     []Record `json:"records"`
	Cursor      Cursor   `json:"cursor"`
	FirstOffset string   `json:"firstOffset"`
	EndOffset   string   `json:"endOffset"`
}

func (r Reader) Read(ctx context.Context, dial Dial, ref string, o ReadOptions) (Page, error) {
	if o.TimeoutMs < 0 || o.TimeoutMs > 30000 {
		return Page{}, errors.New("invalid Kafka read timeout")
	}
	timeout := 10 * time.Second
	if o.TimeoutMs > 0 {
		timeout = time.Duration(o.TimeoutMs) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	p, ok := r.Find(ref)
	if !ok {
		return Page{}, errors.New("undeclared Kafka partition")
	}
	if o.Cursor != nil {
		if o.Cursor.Topic != p.Topic || o.Cursor.Partition != p.Partition {
			return Page{}, errors.New("Kafka cursor belongs to another partition")
		}
		o.Offset = o.Cursor.NextOffset
	}
	if o.Limit == 0 {
		o.Limit = 100
	}
	if o.Limit < 1 || o.Limit > 256 {
		return Page{}, errors.New("invalid Kafka page size")
	}
	client, err := r.client(dial)
	if err != nil {
		return Page{}, err
	}
	defer client.Close()
	first, err := offset(ctx, client, p, -2)
	if err != nil {
		return Page{}, err
	}
	end, err := offset(ctx, client, p, -1)
	if err != nil {
		return Page{}, err
	}
	start := first
	switch o.Offset {
	case "", "earliest":
	case "latest":
		start = end
	default:
		start, err = strconv.ParseInt(o.Offset, 10, 64)
		if err != nil || start < 0 || strconv.FormatInt(start, 10) != o.Offset {
			return Page{}, errors.New("invalid Kafka offset")
		}
	}
	if start < first || start > end {
		return Page{}, errors.New("Kafka cursor outside retained partition")
	}
	out := Page{Records: []Record{}, Cursor: Cursor{p.Topic, p.Partition, strconv.FormatInt(start, 10)}, FirstOffset: strconv.FormatInt(first, 10), EndOffset: strconv.FormatInt(end, 10)}
	if start == end {
		return out, nil
	}
	client.AddConsumePartitions(map[string]map[int32]kgo.Offset{p.Topic: {p.Partition: kgo.NewOffset().At(start)}})
	fetch := client.PollRecords(ctx, o.Limit)
	if err := fetch.Err(); err != nil {
		return Page{}, err
	}
	size := 0
	for _, rec := range fetch.Records() {
		if rec.Topic != p.Topic || rec.Partition != p.Partition || rec.Offset < start || rec.Offset >= end {
			continue
		}
		v := decode(rec)
		raw, err := json.Marshal(v)
		if err != nil {
			return Page{}, err
		}
		if size+len(raw) > 768<<10 {
			if len(out.Records) == 0 {
				return Page{}, errors.New("Kafka record exceeds the Stream result limit")
			}
			break
		}
		size += len(raw)
		out.Records = append(out.Records, v)
		out.Cursor.NextOffset = strconv.FormatInt(rec.Offset+1, 10)
	}
	return out, nil
}

// Consume keeps Kafka group ownership until the sink has durably accepted the batch.
// A failed delivery returns before committing, so the next member can replay.
func (r Reader) Consume(ctx context.Context, dial Dial, accept func(context.Context, []Record) error) error {
	return r.ConsumeWithAssignment(ctx, dial, accept, nil)
}

func (r Reader) ConsumeWithAssignment(ctx context.Context, dial Dial, accept func(context.Context, []Record) error, ready func(bool)) error {
	if r.Options.Group == "" || accept == nil {
		return errors.New("Kafka consumer group and durable receiver are required")
	}
	topics := map[string]bool{}
	var names []string
	for _, p := range r.Options.Partitions {
		if !topics[p.Topic] {
			names = append(names, p.Topic)
			topics[p.Topic] = true
		}
	}
	allowed := map[Partition]bool{}
	for _, p := range r.Options.Partitions {
		allowed[p] = true
	}
	// Kafka assigns whole topics. Leave other partitions and their offsets untouched.
	onAssigned := func(_ context.Context, c *kgo.Client, partitions map[string][]int32) {
		assigned := false
		paused := map[string][]int32{}
		for topic, ids := range partitions {
			for _, id := range ids {
				if !allowed[Partition{topic, id}] {
					paused[topic] = append(paused[topic], id)
				} else {
					assigned = true
				}
			}
		}
		c.PauseFetchPartitions(paused)
		if ready != nil {
			ready(assigned)
		}
	}
	onRevoked := func(_ context.Context, _ *kgo.Client, _ map[string][]int32) {
		if ready != nil {
			ready(false)
		}
	}
	c, e := r.client(dial, kgo.OnPartitionsAssigned(onAssigned), kgo.OnPartitionsRevoked(onRevoked), kgo.OnPartitionsLost(onRevoked), kgo.ConsumerGroup(r.Options.Group), kgo.DisableAutoCommit(), kgo.ConsumeTopics(names...), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), kgo.BlockRebalanceOnPoll())
	if e != nil {
		return e
	}
	defer c.CloseAllowingRebalance()
	for ctx.Err() == nil {
		f := c.PollRecords(ctx, 100)
		if e := f.Err(); e != nil {
			return e
		}
		records := f.Records()
		if len(records) > 0 {
			result := make([]Record, 0, len(records))
			for _, rec := range records {
				if _, ok := r.Find((Partition{rec.Topic, rec.Partition}).Ref()); !ok {
					return errors.New("group assigned a partition outside its Source configuration")
				}
				result = append(result, decode(rec))
			}
			if e = accept(ctx, result); e != nil {
				return e
			}
			if e = c.CommitRecords(ctx, records...); e != nil {
				return e
			}
		}
		c.AllowRebalance()
	}
	return ctx.Err()
}

//go:embed options.schema.json
var optionsSchema []byte

func Schema() map[string]any {
	var out map[string]any
	if err := json.Unmarshal(optionsSchema, &out); err != nil {
		panic(err)
	}
	return out
}
