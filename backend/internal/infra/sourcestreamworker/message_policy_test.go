package sourcestreamworker

// 验证统一界限、入口时间不续期，以及真实 JetStream 的过期和超量淘汰。
import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestFleetNotificationsReuseSeparateAckContext(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_URL")
	if url == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	conn, err := nats.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	ordinary, err := conn.JetStream(nats.PublishAsyncMaxPending(1), nats.PublishAsyncTimeout(time.Second))
	require.NoError(t, err)
	subject := "test.fleet.separate." + uuid.NewString()
	held := make(chan *nats.Msg, 2)
	sub, err := conn.Subscribe(subject, func(msg *nats.Msg) {
		if string(msg.Data) == "held" {
			held <- msg
			return
		}
		_ = msg.Respond([]byte(`{"stream":"PRIVATE_ACK","seq":1}`))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()
	require.NoError(t, conn.Flush())
	worker := &Worker{connection: conn, js: ordinary, policy: messagePolicy{maxAge: time.Hour}}
	defer worker.closeFleetNotificationPublisher()
	contexts, failures := make([]nats.JetStreamContext, 16), make([]error, 16)
	var group sync.WaitGroup
	for i := range contexts {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			contexts[i], failures[i] = worker.fleetNotificationPublisher()
		}(i)
	}
	group.Wait()
	for i := range contexts {
		require.NoError(t, failures[i])
		require.Same(t, contexts[0], contexts[i], "all receiving requests reuse one lazily created context")
	}
	require.NotSame(t, ordinary, contexts[0])
	seed, err := ordinary.PublishAsync(subject, []byte("held"))
	require.NoError(t, err)
	seedMessage := <-held
	ctx, cancel := context.WithTimeout(repo.WithStrictResourceNotifications(context.Background(), true), time.Second)
	defer cancel()
	messages := []repo.ResourceEventNotification{{Subject: subject, ID: uuid.NewString()}, {Subject: subject, ID: uuid.NewString()}}
	for _, failure := range worker.PublishResourceNotifications(ctx, messages) {
		require.NoError(t, failure, "a full ordinary publisher must not stall Fleet's separate ACK context")
	}
	require.Equal(t, 1, ordinary.PublishAsyncPending(), "Fleet cannot consume the ordinary pending slot")
	pending, err := contexts[0].PublishAsync(subject, []byte("held"))
	require.NoError(t, err)
	<-held
	worker.closeFleetNotificationPublisher()
	select {
	case failure := <-pending.Err():
		require.ErrorIs(t, failure, nats.ErrJetStreamPublisherClosed)
	case <-time.After(time.Second):
		t.Fatal("closing the Fleet publisher must release outstanding futures")
	}
	_, err = worker.fleetNotificationPublisher()
	require.ErrorIs(t, err, nats.ErrConnectionClosed)
	require.NoError(t, seedMessage.Respond([]byte(`{"stream":"PRIVATE_ACK","seq":1}`)))
	select {
	case <-seed.Ok():
	case failure := <-seed.Err():
		t.Fatalf("Fleet cleanup affected the ordinary publisher: %v", failure)
	case <-time.After(time.Second):
		t.Fatal("ordinary ACK must remain usable after Fleet cleanup")
	}
}

// A private subject on the dedicated broker controls only PubAck timing. No
// business stream is created or altered: this isolates the client's local async
// capacity failure from a real broker/JetStream acknowledgement error.
func TestFleetNotificationsWaitForSharedPublishCapacity(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_URL")
	if url == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	for _, tc := range []struct {
		name   string
		strict bool
		limit  time.Duration
	}{
		{"ordinary keeps short stall", false, time.Second},
		{"Fleet waits for capacity", true, time.Second},
		{"Fleet honors deadline", true, 25 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := nats.Connect(url)
			require.NoError(t, err)
			defer conn.Close()
			js, err := conn.JetStream(nats.PublishAsyncMaxPending(1), nats.PublishAsyncTimeout(time.Second))
			require.NoError(t, err)
			subject := "test.fleet.capacity." + uuid.NewString()
			var received atomic.Int32
			sub, err := conn.Subscribe(subject, func(msg *nats.Msg) {
				received.Add(1)
				time.Sleep(40 * time.Millisecond)
				_ = msg.Respond([]byte(`{"stream":"PRIVATE_ACK","seq":1}`))
			})
			require.NoError(t, err)
			defer sub.Unsubscribe()
			require.NoError(t, conn.Flush())
			worker := &Worker{connection: conn, js: js, fleetNotifyJS: js, policy: messagePolicy{maxAge: time.Hour}}
			ctx, cancel := context.WithTimeout(repo.WithStrictResourceNotifications(context.Background(), tc.strict), tc.limit)
			defer cancel()
			messages := []repo.ResourceEventNotification{{Subject: subject, ID: uuid.NewString(), Data: []byte("one")}, {Subject: subject, ID: uuid.NewString(), Data: []byte("two")}}
			failures := worker.PublishResourceNotifications(ctx, messages)
			require.Len(t, failures, len(messages))
			switch {
			case !tc.strict:
				require.NoError(t, failures[0])
				require.ErrorIs(t, failures[1], nats.ErrTooManyStalledMsgs)
				require.EqualValues(t, 1, received.Load(), "a stalled message has not been sent")
				t.Logf("confirmed local async-capacity error: %v", failures[1])
			case tc.limit < time.Second:
				require.ErrorIs(t, failures[1], context.DeadlineExceeded)
			default:
				for _, failure := range failures {
					require.NoError(t, failure)
				}
				require.EqualValues(t, 2, received.Load(), "capacity waiting must publish each message exactly once")
			}
		})
	}
	t.Run("Fleet preserves unavailable broker errors", func(t *testing.T) {
		conn, err := nats.Connect(url)
		require.NoError(t, err)
		defer conn.Close()
		js, err := conn.JetStream(nats.PublishAsyncMaxPending(1), nats.PublishAsyncTimeout(time.Second))
		require.NoError(t, err)
		worker := &Worker{connection: conn, js: js, policy: messagePolicy{maxAge: time.Hour}}
		ctx, cancel := context.WithTimeout(repo.WithStrictResourceNotifications(context.Background(), true), time.Second)
		defer cancel()
		messages := []repo.ResourceEventNotification{{Subject: "test.fleet.unavailable." + uuid.NewString(), ID: uuid.NewString()}, {Subject: "test.fleet.unavailable." + uuid.NewString(), ID: uuid.NewString()}}
		for _, failure := range worker.PublishResourceNotifications(ctx, messages) {
			require.ErrorIs(t, failure, nats.ErrNoResponders)
		}
		require.NoError(t, ctx.Err(), "permanent broker errors must not be retried until the deadline")
	})
}

func TestRawIdentitySealsExpiryAcrossRedeliveryAndPolicyChange(t *testing.T) {
	origin := time.Now().Add(-24 * time.Hour).Truncate(time.Millisecond)
	original := messagePolicy{maxAge: time.Hour}
	input := sourcestream.RawInput{MessageID: original.newRawID(origin.UnixMilli()), Input: sourcestream.SourceInput{ReceivedAt: origin.UnixMilli()}}
	expires := origin.Add(time.Hour)
	require.Equal(t, expires.UnixMilli(), repo.StreamRawExpiry(input.MessageID))
	expanded := messagePolicy{maxAge: 7 * 24 * time.Hour}
	input.Input.ReceivedAt = time.Now().UnixMilli()
	wire, err := json.Marshal(input)
	require.NoError(t, err)
	require.Equal(t, expires.UnixMilli(), expanded.deadline("tier0.raw.source.1", wire, time.Now()).UnixMilli())
	require.Equal(t, expires.UnixMilli(), expanded.rawDeadline(input, time.Now()).UnixMilli())
	parts := strings.Split(input.MessageID, ".")
	for _, id := range []string{uuid.NewString(), "raw1.0." + parts[2], "raw1.0" + parts[1] + "." + parts[2], "raw1." + parts[1] + "." + strings.Repeat("!", 22), "raw1." + parts[1] + "." + strings.Repeat("B", 22)} {
		require.Zero(t, repo.StreamRawExpiry(id))
	}
}

func TestMessagePolicyDefaultsAndValidation(t *testing.T) {
	names := []string{"SOURCE_STREAM_MESSAGE_MAX_AGE_SECONDS", "SOURCE_STREAM_MESSAGE_MAX_MSGS", "SOURCE_STREAM_MESSAGE_MAX_BYTES"}
	for _, name := range names {
		t.Setenv(name, "")
	}
	p, err := loadMessagePolicy()
	require.NoError(t, err)
	require.Equal(t, time.Hour, p.maxAge)
	require.EqualValues(t, 100000, p.maxMsgs)
	require.EqualValues(t, 1<<30, p.maxBytes)
	for _, name := range names {
		for _, invalid := range []string{"0", "-1", "bad", "9223372036854775808"} {
			t.Setenv(name, invalid)
			_, err = loadMessagePolicy()
			require.ErrorContains(t, err, name)
		}
		t.Setenv(name, "")
	}
	t.Setenv(names[0], "31536001")
	_, err = loadMessagePolicy()
	require.Error(t, err, "duration overflow/unsupported retention must not become unlimited")
	t.Setenv(names[0], "60")
	t.Setenv(names[1], "2")
	t.Setenv(names[2], "2048")
	p, err = loadMessagePolicy()
	require.NoError(t, err)
	require.Equal(t, messagePolicy{time.Minute, 2, 2048}, p)
}

func TestMessagePolicyIngressDeadline(t *testing.T) {
	p := messagePolicy{maxAge: time.Hour}
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := now.Add(-2 * time.Hour)
	for _, message := range []struct{ subject, data string }{
		{"tier0.raw.source.1", fmt.Sprintf(`{"input":{"receivedAt":%d}}`, old.UnixMilli())},
		{"tier0.events.topic.1", fmt.Sprintf(`{"receivedAt":%q}`, old.Format(time.RFC3339Nano))},
		{"tier0.delivery.task.1", fmt.Sprintf(`{"receivedAt":%d}`, old.UnixMilli())},
	} {
		require.WithinDuration(t, old.Add(time.Hour), p.deadline(message.subject, []byte(message.data), now), 0)
	}
	for _, message := range []struct{ subject, data string }{
		{"tier0.raw.source.1", fmt.Sprintf(`{"input":{"receivedAt":%d}}`, now.Add(time.Hour).UnixMilli())},
		{"tier0.events.topic.1", `{invalid`},
		{"tier0.delivery.task.1", `{"id":"old-envelope"}`},
		{"tier0.dlq.RAW", `{"input":{"receivedAt":1}}`},
	} {
		require.WithinDuration(t, now.Add(time.Hour), p.deadline(message.subject, []byte(message.data), now), 0)
	}
}

func TestMessagePolicyRealJetStreamLimits(t *testing.T) {
	url := os.Getenv("TEST_SOURCE_NATS_URL")
	if url == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	conn, err := nats.Connect(url)
	require.NoError(t, err)
	defer conn.Close()
	js, err := conn.JetStream()
	require.NoError(t, err)
	for _, mode := range []string{"count", "bytes", "age", "update"} {
		t.Run(mode, func(t *testing.T) {
			name := "POLICY_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			subject := "test.policy." + name
			config := nats.StreamConfig{Name: name, Subjects: []string{subject}, Storage: nats.FileStorage, Retention: nats.LimitsPolicy, Replicas: 1}
			p := messagePolicy{maxAge: time.Hour, maxMsgs: 100000, maxBytes: 1 << 30}
			switch mode {
			case "count", "update":
				p.maxMsgs = 2
			case "bytes":
				p.maxBytes = 2500
			case "age":
				p.maxAge = 300 * time.Millisecond
				config.Duplicates = 2 * time.Minute
			}
			if mode != "update" {
				p.apply(&config)
			} else {
				config.Discard, config.MaxAge = nats.DiscardNew, 7*24*time.Hour
			}
			_, err := js.AddStream(&config)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, js.DeleteStream(name)) })
			if mode == "update" {
				for i := 0; i < 4; i++ {
					_, err = js.Publish(subject, []byte("before"))
					require.NoError(t, err)
				}
				info, err := js.StreamInfo(name)
				require.NoError(t, err)
				config = info.Config
				p.apply(&config)
				_, err = js.UpdateStream(&config)
				require.NoError(t, err)
			}
			for i := 0; i < 4; i++ {
				_, err = js.Publish(subject, []byte(fmt.Sprintf("%d-%s", i, strings.Repeat("x", 1000))))
				require.NoError(t, err, "DiscardOld must accept fresh messages under pressure")
			}
			info, err := js.StreamInfo(name)
			require.NoError(t, err)
			require.Equal(t, nats.DiscardOld, info.Config.Discard)
			switch mode {
			case "count", "update":
				require.EqualValues(t, 2, info.State.Msgs)
			case "bytes":
				require.LessOrEqual(t, info.State.Bytes, uint64(2500))
				require.Less(t, info.State.Msgs, uint64(4))
			case "age":
				require.Eventually(t, func() bool {
					info, err := js.StreamInfo(name)
					return err == nil && info.State.Msgs == 0
				}, 5*time.Second, 50*time.Millisecond)
			}
			if mode != "age" {
				last, err := js.GetLastMsg(name, subject)
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(string(last.Data), "3-"), "retain newest message")
			}
		})
	}
}

func TestCollectorNotificationsKeepIngressDeadline(t *testing.T) {
	conn, js := programTestNATS(t)
	subject := repo.MetadataEventSubject("", "temperature")
	_, err := js.AddStream(&nats.StreamConfig{Name: "NOTICES", Subjects: []string{subject}})
	require.NoError(t, err)
	w := &Worker{connection: conn, js: js, policy: messagePolicy{maxAge: time.Hour}}
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := now.Add(-2 * time.Hour)
	payload := func(at time.Time) []byte {
		return []byte(fmt.Sprintf(`{"receivedAt":%q}`, at.Format(time.RFC3339Nano)))
	}
	messages := []repo.ResourceEventNotification{
		{Subject: subject, ID: "expired", ReceivedAt: old, Data: []byte(`{}`)},
		{Subject: subject, ID: "live", ReceivedAt: now, Data: payload(now)},
		{Subject: subject, ID: "legacy-expired", Data: payload(old)},
		{Subject: subject, ID: "legacy-live", Data: payload(now)},
	}
	for _, err := range w.PublishResourceNotifications(repo.WithCollectorNotificationCapacity(t.Context()), messages) {
		require.NoError(t, err)
	}
	info, err := js.StreamInfo("NOTICES")
	require.NoError(t, err)
	require.EqualValues(t, 2, info.State.Msgs)
	for i, id := range []string{"live", "legacy-live"} {
		message, err := js.GetMsg("NOTICES", info.State.FirstSeq+uint64(i))
		require.NoError(t, err)
		require.Equal(t, id, message.Header.Get(nats.MsgIdHdr))
		require.Equal(t, payload(now), message.Data)
	}
}

func TestCollectorNotificationsRefillBeforeSlowWindowCompletes(t *testing.T) {
	conn, _ := programTestNATS(t)
	js, err := conn.JetStream(nats.PublishAsyncMaxPending(notificationPublishPending), nats.PublishAsyncTimeout(3*time.Second))
	require.NoError(t, err)
	subject := "test.collector.pipeline." + uuid.NewString()
	held := make(chan *nats.Msg, 1)
	refilled := make(chan struct{}, 1)
	sub, err := conn.Subscribe(subject, func(message *nats.Msg) {
		switch string(message.Data) {
		case "1":
			held <- message
			return
		case "128":
			refilled <- struct{}{}
		}
		_ = message.Respond([]byte(`{"stream":"PRIVATE_ACK","seq":1}`))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()
	require.NoError(t, conn.Flush())
	worker := &Worker{connection: conn, js: js, policy: messagePolicy{maxAge: time.Hour}}
	messages := make([]repo.ResourceEventNotification, 270)
	for i := range messages {
		messages[i] = repo.ResourceEventNotification{Subject: subject, ID: uuid.NewString(), Data: []byte(fmt.Sprint(i))}
	}
	ctx, cancel := context.WithTimeout(repo.WithCollectorNotificationCapacity(context.Background()), 3*time.Second)
	defer cancel()
	finished := make(chan []error, 1)
	go func() { finished <- worker.PublishResourceNotifications(ctx, messages) }()
	var slow *nats.Msg
	select {
	case slow = <-held:
	case <-ctx.Done():
		t.Fatal("slow notification was not sent")
	}
	select {
	case <-refilled:
	case <-ctx.Done():
		t.Fatal("publisher waited for the whole window before refilling")
	}
	require.NoError(t, slow.Respond([]byte(`{"error":{"code":503,"description":"rejected"}}`)))
	select {
	case failures := <-finished:
		require.Len(t, failures, len(messages))
		for i, failure := range failures {
			if i == 1 {
				require.Error(t, failure)
			} else {
				require.NoError(t, failure, "notification %d", i)
			}
		}
	case <-ctx.Done():
		t.Fatal("publisher did not complete")
	}
}

func TestCollectorNotificationsWaitForLocalPublishCapacity(t *testing.T) {
	conn, _ := programTestNATS(t)
	js, err := conn.JetStream(nats.PublishAsyncMaxPending(1), nats.PublishAsyncTimeout(time.Second))
	require.NoError(t, err)
	subject := "test.collector.capacity." + uuid.NewString()
	var received atomic.Int32
	sub, err := conn.Subscribe(subject, func(message *nats.Msg) {
		received.Add(1)
		time.Sleep(40 * time.Millisecond)
		_ = message.Respond([]byte(`{"stream":"PRIVATE_ACK","seq":1}`))
	})
	require.NoError(t, err)
	defer sub.Unsubscribe()
	require.NoError(t, conn.Flush())
	worker := &Worker{connection: conn, js: js, policy: messagePolicy{maxAge: time.Hour}}
	messages := []repo.ResourceEventNotification{{Subject: subject, ID: uuid.NewString(), Data: []byte("one")}, {Subject: subject, ID: uuid.NewString(), Data: []byte("two")}}
	ctx, cancel := context.WithTimeout(repo.WithCollectorNotificationCapacity(context.Background()), time.Second)
	defer cancel()
	failures := worker.PublishResourceNotifications(ctx, messages)
	require.Len(t, failures, len(messages))
	for _, failure := range failures {
		require.NoError(t, failure)
	}
	require.EqualValues(t, 2, received.Load())

	missing := "test.collector.missing." + uuid.NewString()
	messages = []repo.ResourceEventNotification{{Subject: missing, ID: uuid.NewString()}, {Subject: missing, ID: uuid.NewString()}}
	failures = worker.PublishResourceNotifications(ctx, messages)
	for _, failure := range failures {
		require.ErrorIs(t, failure, nats.ErrNoResponders)
	}
	require.NoError(t, ctx.Err(), "broker errors must not be retried until the deadline")
}
