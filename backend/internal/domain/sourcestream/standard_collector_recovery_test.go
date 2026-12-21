package sourcestream

// 使用真实 PostgreSQL、文件型 JetStream 和重新启动的消费者进程验证提交、通知与 ACK 的独立故障窗口。
import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/domain/dataingest"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

// Each child consumes the same durable delivery in a fresh process. The parent
// cannot manufacture a successful retry by reusing objects from a previous run.
func TestStandardCollectorCrashRecovery(t *testing.T) {
	broker := os.Getenv("TEST_SOURCE_NATS_URL")
	if broker == "" {
		t.Skip("requires dedicated TEST_SOURCE_NATS_URL")
	}
	conn, err := nats.Connect(broker)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	js, err := conn.JetStream()
	require.NoError(t, err)
	type delivery struct {
		BatchID string
		Inputs  []RawInput
	}
	const events = "BATCH_CRASH_EVENTS"
	const raw = "BATCH_CRASH_RAW"
	const durable = "recover"
	if stage := os.Getenv("TIER0_TEST_CRASH_STAGE"); stage != "" {
		dsn := os.Getenv("TIER0_TEST_CRASH_DB")
		ctx := programV2ServiceContext("uns.read", "uns.write", "uns.source", "uns.stream.manage", "uns.stream.execute")
		db, err := repo.Open(ctx, config.DatabaseConf{UnsDbUrl: dsn})
		require.NoError(t, err)
		service := New(&sourceEventTestRuntime{}, &sourceEventTestExecutor{}, "")
		service.SetAsyncReady(func() bool { return true })
		service.SetWatchState(func(WatchQuery) string { return "ready" })
		require.NoError(t, service.StartProgramExecutions(ctx))
		sink, err := dataingest.New(ctx, config.DataIngestConf{Enabled: true}, dsn)
		require.NoError(t, err)
		service.SetProgramUNS(nil, sink)
		require.NoError(t, repo.ConfigureResourceEventBatchPublisher(db.UnsDB(), func(ctx context.Context, messages []repo.ResourceEventNotification) []error {
			if stage == "committed" {
				// Capture exactly the post-commit publisher arguments before
				// sending anything. The evidence is external to the crashed process.
				raw, err := json.Marshal(messages)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(os.Getenv("TIER0_TEST_CRASH_EVIDENCE"), raw, 0600))
				os.Exit(73)
			}
			for _, message := range messages {
				_, err := js.Publish(events+"."+message.Subject, message.Data, nats.MsgId(message.ID), nats.Context(ctx))
				require.NoError(t, err)
			}
			if stage == "published" {
				os.Exit(73)
			}
			return make([]error, len(messages))
		}))
		sub, err := js.PullSubscribe(raw, durable, nats.Bind(raw, durable))
		require.NoError(t, err)
		messages, err := sub.Fetch(1, nats.MaxWait(5*time.Second))
		require.NoError(t, err)
		var d delivery
		require.NoError(t, json.Unmarshal(messages[0].Data, &d))
		md, err := messages[0].Metadata()
		require.NoError(t, err)
		require.EqualValues(t, map[string]int{"committed": 1, "published": 2, "before-ack": 3, "recovered": 4}[stage], md.NumDelivered)
		require.NoError(t, service.ProcessStandardCollectorBatch(ctx, d.BatchID, d.Inputs, sink))
		if stage == "before-ack" {
			os.Exit(73)
		}
		require.Equal(t, "recovered", stage)
		require.NoError(t, messages[0].AckSync())
		return
	}

	f := newStandardCollectorFixture(t)
	const count = 16
	batchID, inputs := standardCollectorRaws(t, f, count)
	for _, cfg := range []nats.StreamConfig{
		{Name: raw, Subjects: []string{raw}, Storage: nats.FileStorage},
		{Name: events, Subjects: []string{events + ".>"}, Storage: nats.FileStorage, Duplicates: time.Minute},
	} {
		_, err := js.AddStream(&cfg)
		require.NoError(t, err)
		t.Cleanup(func() { _ = js.DeleteStream(cfg.Name) })
	}
	_, err = js.AddConsumer(raw, &nats.ConsumerConfig{Durable: durable, AckPolicy: nats.AckExplicitPolicy, AckWait: time.Second})
	require.NoError(t, err)
	wire, err := json.Marshal(delivery{batchID, inputs})
	require.NoError(t, err)
	_, err = js.Publish(raw, wire, nats.MsgId(batchID))
	require.NoError(t, err)
	var name string
	require.NoError(t, f.store.UnsDB().Raw("SELECT current_database()").Scan(&name).Error)
	dsn, err := url.Parse(testkit.DSN())
	require.NoError(t, err)
	dsn.Path = "/" + name
	evidence := filepath.Join(t.TempDir(), "notifications.json")
	var expected []repo.ResourceEventNotification
	for _, stage := range []string{"committed", "published", "before-ack", "recovered"} {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStandardCollectorCrashRecovery$", "-test.v")
		child.Env = append(os.Environ(), "TIER0_TEST_CRASH_DB="+dsn.String(), "TIER0_TEST_CRASH_STAGE="+stage, "TIER0_TEST_CRASH_EVIDENCE="+evidence)
		output, err := child.CombinedOutput()
		if stage == "recovered" {
			require.NoError(t, err, "%s", output)
		} else {
			var status *exec.ExitError
			require.True(t, errors.As(err, &status), "%s", output)
			require.Equal(t, 73, status.ExitCode(), "%s", output)
		}
		var samples struct{ Total, Matched, Distinct int }
		require.NoError(t, f.store.UnsDB().Raw(`SELECT count(*) AS total,
			count(*) FILTER (WHERE record_id = 'point-' || (data->>'reading')) AS matched,
			count(DISTINCT record_id) AS distinct FROM public.uns_sample`).Scan(&samples).Error)
		require.Equal(t, count, samples.Total)
		require.Equal(t, count, samples.Matched)
		require.Equal(t, count, samples.Distinct)
		require.EqualValues(t, 1, sourceEventCount(t, f, "public.uns_stream_batch_receipt"))
		require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
		info, err := js.StreamInfo(events)
		require.NoError(t, err)
		if stage == "committed" {
			require.Zero(t, info.State.Msgs)
			var pending []byte
			require.NoError(t, f.store.UnsDB().Raw("SELECT pending_events FROM public.uns_stream_batch_receipt").Row().Scan(&pending))
			require.NotEmpty(t, pending)
			snapshot, err := os.ReadFile(evidence)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(snapshot, &expected))
			require.NotEmpty(t, expected)
		} else {
			require.EqualValues(t, len(expected), info.State.Msgs)
			for i, event := range expected {
				message, err := js.GetMsg(events, info.State.FirstSeq+uint64(i))
				require.NoError(t, err)
				require.Equal(t, event.ID, message.Header.Get(nats.MsgIdHdr))
				require.Equal(t, event.Data, message.Data)
			}
		}
		consumer, err := js.ConsumerInfo(raw, durable)
		require.NoError(t, err)
		require.Equal(t, map[bool]int{true: 0, false: 1}[stage == "recovered"], consumer.NumAckPending)
		t.Logf("%s: samples=%d batches=1 events=%d pendingRaw=%d delivery=%d", stage, samples.Total, info.State.Msgs, consumer.NumAckPending, consumer.Delivered.Consumer)
	}
}
