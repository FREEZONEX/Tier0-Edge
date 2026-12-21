package sourcestreamworker

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// TestRawLoad publishes synthetic RAW envelopes at a target rate. It is the only
// way to load the ingest window pipeline without an MQTT device ingress: the
// worker consumes exactly these subjects. Environment:
//
//	RAW_NATS_URL, RAW_SOURCE_ID, RAW_STREAM_ID, RAW_VERSION_ID, RAW_ENTRY_ID,
//	RAW_RESOURCE, RAW_RATE, RAW_SECONDS, RAW_WORKERS
func TestRawLoad(t *testing.T) {
	url := os.Getenv("RAW_NATS_URL")
	if url == "" {
		t.Skip("set RAW_NATS_URL to publish synthetic RAW envelopes")
	}
	mustInt := func(key string) int64 {
		value, err := strconv.ParseInt(os.Getenv(key), 10, 64)
		if err != nil || value <= 0 {
			t.Fatalf("%s must be a positive integer", key)
		}
		return value
	}
	sourceID := mustInt("RAW_SOURCE_ID")
	streamID := mustInt("RAW_STREAM_ID")
	versionID := mustInt("RAW_VERSION_ID")
	sourceRevision := int64(1)
	if raw := os.Getenv("RAW_SOURCE_REVISION"); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil {
			sourceRevision = parsed
		}
	}
	entryID := os.Getenv("RAW_ENTRY_ID")
	resource := os.Getenv("RAW_RESOURCE")
	if resource == "" {
		resource = "mqtt:telemetry/value"
	}
	rate := mustInt("RAW_RATE")
	seconds := mustInt("RAW_SECONDS")
	workers := int(mustInt("RAW_WORKERS"))
	batch := int64(1)
	if raw := os.Getenv("RAW_BATCH"); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			batch = parsed
		}
	}

	conn, err := nats.Connect(url, nats.Timeout(5*time.Second), nats.MaxReconnects(-1))
	if err != nil {
		t.Fatalf("connect nat: %v", err)
	}
	defer conn.Close()
	js, err := conn.JetStream(nats.MaxWait(10*time.Second), nats.PublishAsyncMaxPending(65536))
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	subject := fmt.Sprintf("tier0.raw.source.%d", sourceID)
	// RAW identities carry their own retention stamp: raw1.<base36 ms>.<digest>.
	// The stamp is the RAW retention deadline, not the creation time: the
	// collector drops members whose deadline already passed.
	retention := int64(300000)
	if raw := os.Getenv("RAW_RETENTION_MS"); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			retention = parsed
		}
	}
	rawID := func(now int64) string {
		var digest [16]byte
		_, _ = rand.Read(digest[:])
		return fmt.Sprintf("raw1.%s.%s", strconv.FormatInt(now+retention, 36), base64.RawURLEncoding.EncodeToString(digest[:]))
	}

	base := time.Now().UnixMilli()
	// A synthetic run reuses one Record, so receive times must not overlap an
	// earlier run or the Sample upsert collapses rows instead of adding them.
	if state, err := os.ReadFile("/tmp/rawload.base"); err == nil {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(string(state)), 10, 64); err == nil && parsed > base {
			base = parsed
		}
	}
	var seq atomic.Int64
	var acked atomic.Int64
	var failed atomic.Int64
	var wg sync.WaitGroup
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	perWorkerRate := float64(rate) / float64(workers)
	envelopesPerWorker := perWorkerRate / float64(batch)
	if envelopesPerWorker < 1 {
		envelopesPerWorker = 1
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			interval := time.Duration(float64(time.Second) / envelopesPerWorker)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for time.Now().Before(deadline) {
				<-ticker.C
				n := seq.Add(1)
				now := time.Now().UnixMilli()
				messageID := rawID(now)
				var body string
				if batch == 1 {
					body = fmt.Sprintf(
						`{"messageId":%q,"sourceId":%d,"input":{"resourceRef":%q,"data":{"value":%d},"receivedAt":%d},"plans":[{"entryId":%q,"sourceId":%d,"streamId":%d,"versionId":%d,"sourceRevision":%d}]}`,
						messageID, sourceID, resource, n, base+n, entryID, sourceID, streamID, versionID, sourceRevision)
				} else {
					members := make([]string, 0, batch)
					for m := int64(0); m < batch; m++ {
						seqID := n*batch + m
						// Distinct receive times keep every member a separate
						// Sample row; a shared time collapses the window upsert.
						members = append(members, fmt.Sprintf(`{"messageId":%q,"input":{"resourceRef":%q,"receivedAt":%d,"data":{"value":%d}}}`, rawID(now), resource, base+seqID, seqID))
					}
					body = fmt.Sprintf(
						`{"collectorBatch":[%s],"messageId":%q,"sourceId":%d,"plans":[{"entryId":%q,"sourceId":%d,"streamId":%d,"versionId":%d,"sourceRevision":%d}]}`,
						strings.Join(members, ","), messageID, sourceID, entryID, sourceID, streamID, versionID, sourceRevision)
				}
				if batch > 1 {
					// Envelope rates stay around tens per second, so a
					// synchronous publish is cheap and makes every rejected
					// envelope explicit instead of vanishing in an async error.
					if _, err := js.Publish(subject, []byte(body), nats.MsgId(messageID)); err != nil {
						failed.Add(1)
						continue
					}
					acked.Add(batch)
				} else {
					if _, err := js.PublishAsync(subject, []byte(body), nats.MsgId(messageID)); err != nil {
						failed.Add(1)
						continue
					}
					acked.Add(1)
					if n%2048 == 0 {
						// Drain the accepted tail so the pending window stays bounded.
						js.PublishAsyncComplete()
					}
				}
			}
		}(w)
	}
	started := time.Now()
	wg.Wait()
	_ = os.WriteFile("/tmp/rawload.base", []byte(strconv.FormatInt(base+rate*seconds+1000, 10)), 0o644)
	select {
	case <-js.PublishAsyncComplete():
	case <-time.After(10 * time.Second):
	}
	elapsed := time.Since(started)
	t.Logf("published=%d failed=%d published_rate=%.0f/s acked_rate=%.0f/s elapsed=%s",
		acked.Load(), failed.Load(),
		float64(acked.Load())/elapsed.Seconds(), float64(acked.Load())/elapsed.Seconds(), elapsed.Round(time.Millisecond))
}

// TestRawDlqProbe prints the failure headers of the newest dead-lettered RAW
// envelope so a rejected synthetic load can be corrected.
func TestRawDlqProbe(t *testing.T) {
	url := os.Getenv("RAW_NATS_URL")
	if url == "" {
		t.Skip("set RAW_NATS_URL to inspect the dead-letter queue")
	}
	conn, err := nats.Connect(url, nats.Timeout(5*time.Second))
	if err != nil {
		t.Fatalf("connect nat: %v", err)
	}
	defer conn.Close()
	js, err := conn.JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	info, err := js.StreamInfo("TIER0_SOURCE_DLQ")
	if err != nil {
		t.Fatalf("dlq info: %v", err)
	}
	if info.State.Msgs == 0 {
		t.Log("dlq is empty")
		return
	}
	msg, err := js.GetMsg("TIER0_SOURCE_DLQ", info.State.LastSeq)
	if err != nil {
		t.Fatalf("dlq get: %v", err)
	}
	for key, values := range msg.Header {
		t.Logf("header %s=%s", key, values)
	}
	t.Logf("data=%.400s", string(msg.Data))
}

// TestRawPurge clears the synthetic RAW backlog so each load step starts clean.
func TestRawPurge(t *testing.T) {
	url := os.Getenv("RAW_NATS_URL")
	if url == "" {
		t.Skip("set RAW_NATS_URL to purge the synthetic RAW backlog")
	}
	conn, err := nats.Connect(url, nats.Timeout(5*time.Second))
	if err != nil {
		t.Fatalf("connect nat: %v", err)
	}
	defer conn.Close()
	js, err := conn.JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	for _, name := range []string{"TIER0_SOURCE_RAW", "TIER0_SOURCE_DLQ"} {
		if err := js.PurgeStream(name, nats.Context(context.Background())); err != nil {
			t.Logf("purge %s: %v", name, err)
			continue
		}
		info, infoErr := js.StreamInfo(name)
		if infoErr == nil {
			t.Logf("purged %s: msgs=%d", name, info.State.Msgs)
		}
	}
}

// TestRawInspect prints the stored headers of the newest RAW envelope so a
// rejected collector batch can be compared with decodeCollectorBatch.
func TestRawInspect(t *testing.T) {
	url := os.Getenv("RAW_NATS_URL")
	if url == "" {
		t.Skip("set RAW_NATS_URL to inspect the RAW stream")
	}
	conn, err := nats.Connect(url, nats.Timeout(5*time.Second))
	if err != nil {
		t.Fatalf("connect nat: %v", err)
	}
	defer conn.Close()
	js, err := conn.JetStream()
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	info, err := js.StreamInfo("TIER0_SOURCE_RAW")
	if err != nil {
		t.Fatalf("stream info: %v", err)
	}
	t.Logf("stream msgs=%d bytes=%d first=%d last=%d consumers=%d", info.State.Msgs, info.State.Bytes, info.State.FirstSeq, info.State.LastSeq, info.State.Consumers)
	t.Logf("stream maxMsgs=%d maxBytes=%d maxAge=%v discard=%v retention=%v", info.Config.MaxMsgs, info.Config.MaxBytes, info.Config.MaxAge, info.Config.Discard, info.Config.Retention)
	msg, err := js.GetMsg("TIER0_SOURCE_RAW", info.State.LastSeq)
	if err != nil {
		t.Fatalf("get msg: %v", err)
	}
	for key, values := range msg.Header {
		t.Logf("header %s=%s", key, values)
	}
	last := len(msg.Data)
	if last > 120 {
		last = 120
	}
	t.Logf("subject=%s data=%.120s", msg.Subject, string(msg.Data[:last]))
}
