package sourcestreamworker

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestCollectorAdmissionLimitsConcurrentWorkAndCancelsWaiters(t *testing.T) {
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	process := collectorAdmissionWithLimit(2, func(context.Context, collectorEnvelope) error {
		entered <- struct{}{}
		<-release
		return nil
	})
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- process(t.Context(), collectorEnvelope{}) }()
	}
	for range 2 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatal("collector work did not start")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, process(ctx, collectorEnvelope{}), context.Canceled)
	select {
	case <-entered:
		t.Fatal("canceled waiter entered saturated collector")
	default:
	}
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.NoError(t, process(t.Context(), collectorEnvelope{}))
}

func TestOPCUAWindowDrainsInterruptedReadAndCancelsBlockedReader(t *testing.T) {
	readErr := errors.New("lost connection")
	persistErr := errors.New("durable rejection")
	for _, fail := range []bool{false, true} {
		count := 0
		stopped := make(chan struct{})
		err := watchOPCUAWindows(context.Background(), func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
			defer close(stopped)
			for i := 0; i < 2*mappedIngressWindow+3 || fail; i++ {
				if err := emit(sourcestream.SourceInput{ReceivedAt: int64(i)}); err != nil {
					return err
				}
			}
			return readErr
		}, func(inputs []sourcestream.SourceInput) error {
			require.LessOrEqual(t, len(inputs), mappedIngressWindow)
			for _, input := range inputs {
				require.EqualValues(t, count, input.ReceivedAt)
				count++
			}
			if fail {
				return persistErr
			}
			return nil
		})
		if fail {
			require.ErrorIs(t, err, persistErr)
		} else {
			require.ErrorIs(t, err, readErr)
			require.Equal(t, 2*mappedIngressWindow+3, count)
		}
		select {
		case <-stopped:
		default:
			t.Fatal("reader still running after watch returned")
		}
	}
}

// 按轮采集的标量点表应在收到全部点位时立即提交，无需等待下一轮。
func TestScalarPollIngressWindow(t *testing.T) {
	for _, protocol := range []string{"ads:", "ethercat:", "io-link:", "keyence-iv2:", "profinet-io:", "profibus-dp:"} {
		refs := make([]string, 32)
		for i := range refs {
			refs[i] = protocol + strconv.Itoa(i)
		}
		group := []sourcestream.ExecutionPlan{{Entry: &streamexec.ProgramEntry{ResourceRefs: refs}}}
		limit := collectorIngressWindow(group)
		require.Equal(t, len(refs), limit)
		refs[0] = "mqtt:data/#"
		require.Equal(t, partitionedIngressWindow, collectorIngressWindow(group))
	}
}

func TestPartitionedIngressWindowCoalescesWithoutReordering(t *testing.T) {
	require.Equal(t, sourcestream.MaxRawSampleWindowSize, collectorIngressWindow(nil))
	require.Equal(t, partitionedIngressWindow, collectorIngressWindow([]sourcestream.ExecutionPlan{{}}))
	readErr := errors.New("watch finished")
	count, largest := 0, 0
	err := watchMappedWindows(context.Background(), func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
		for i := 0; i < partitionedIngressWindow+100; i++ {
			if err := emit(sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: int64(i)}); err != nil {
				return err
			}
		}
		return readErr
	}, func(inputs []sourcestream.SourceInput) (int, error) {
		largest = max(largest, len(inputs))
		require.LessOrEqual(t, len(inputs), partitionedIngressWindow)
		for _, input := range inputs {
			require.EqualValues(t, count, input.ReceivedAt)
			count++
		}
		return len(inputs), nil
	}, partitionedIngressWindow)
	require.ErrorIs(t, err, readErr)
	require.Equal(t, partitionedIngressWindow+100, count)
	require.Greater(t, largest, sourcestream.MaxRawSampleWindowSize)
}

func TestPartitionedIngressWindowBoundsLargeInputs(t *testing.T) {
	readErr := errors.New("watch finished")
	payload := strings.Repeat("x", 8<<20)
	count := 0
	err := watchMappedWindows(context.Background(), func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
		for i := 0; i < 5; i++ {
			if err := emit(sourcestream.SourceInput{ResourceRef: "opcua:point", ReceivedAt: int64(i), Data: payload}); err != nil {
				return err
			}
		}
		return readErr
	}, func(inputs []sourcestream.SourceInput) (int, error) {
		require.LessOrEqual(t, len(inputs), 3)
		for _, input := range inputs {
			require.EqualValues(t, count, input.ReceivedAt)
			count++
		}
		return len(inputs), nil
	}, partitionedIngressWindow)
	require.ErrorIs(t, err, readErr)
	require.Equal(t, 5, count)
}

func TestMappedWindowDurableOrderAndLiveBindings(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	conn, js := programTestNATS(t)
	w := &Worker{connection: conn, ingressJS: js, service: sourcestream.New(nil, nil, ""), policy: messagePolicy{maxAge: time.Minute}}
	const point = "opcua:ns=2;s=test"
	r := repo.NewSourceStreamRepo(store)
	source := programFixtureSource(t, store, repo.Source{ID: 8101, Name: "mapped-ingress", Protocol: "opcua", Document: "{}", Resources: "[]"})
	resources := []string{point}
	manifest := streamexec.ProgramManifest{
		Sources: []streamexec.ProgramSource{{ID: "8101", Resources: resources}},
		Topics:  []streamexec.ProgramTopic{},
		Entries: []streamexec.ProgramEntry{{ID: "entry", Kind: "source-event", SourceID: "8101", ResourceRefs: resources}},
	}
	stream, version := programFixtureActive(t, r, "mapped", programWorkerDefinition(t, "mapped"), manifest, []repo.StreamSourceSnapshot{
		{Alias: "8101", SourceID: source.ID, ConfigRevision: source.ConfigRevision, Resources: resources},
	})
	group, err := w.service.WatchPlans(ctx)
	require.NoError(t, err)
	require.Len(t, group, 1)
	inputs := []sourcestream.SourceInput{{ResourceRef: point, Data: "a"}, {ResourceRef: "unmatched"}, {ResourceRef: point, Data: "b"}}
	observed := 0
	matcher := w.service.NewSourceInputMatcher()
	publish := func() {
		_, err := w.publishMappedInputs(ctx, matcher, source.ID, source.ConfigRevision, group, inputs, func(int64) { observed++ })
		require.NoError(t, err)
	}
	check := func(name, generation string) {
		info, err := js.StreamInfo(name)
		require.NoError(t, err)
		require.EqualValues(t, 2, info.State.Msgs)
		for i, expected := range []string{"a", "b"} {
			msg, err := js.GetMsg(name, info.State.FirstSeq+uint64(i))
			require.NoError(t, err)
			var raw sourcestream.RawInput
			require.NoError(t, json.Unmarshal(msg.Data, &raw))
			require.Equal(t, expected, raw.Input.Data)
			require.Equal(t, raw.MessageID, msg.Header.Get(nats.MsgIdHdr))
			require.Len(t, raw.Plans, 1)
			require.Equal(t, generation, raw.Plans[0].RolloutBindingIdentity)
		}
	}
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	_, err = js.AddStream(&nats.StreamConfig{Name: "TIER0_SOURCE_RAW", MaxMsgs: 10000, MaxBytes: 1 << 20, Subjects: []string{"tier0.raw.source.*"}, Duplicates: time.Minute})
	require.NoError(t, err)
	_, err = js.AddConsumer("TIER0_SOURCE_RAW", &nats.ConsumerConfig{Durable: "tier0-source-raw-v1", AckPolicy: nats.AckExplicitPolicy})
	require.NoError(t, err)
	require.NoError(t, ensureDurableCollectorStream(ctx, js, 10, 1<<20))
	require.NoError(t, ensurePartitionedCollectorStream(ctx, js, 10, 1<<20))
	w.durableSamples, err = openDurableCollectorConsumer(ctx, js)
	require.NoError(t, err)
	_, err = js.Publish(durableCollectorSubjectPrefix+"8101", []byte("pending"))
	require.NoError(t, err)
	blocked, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	_, err = w.publishMappedInputs(blocked, matcher, source.ID, source.ConfigRevision, group, inputs, func(int64) { observed++ })
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	info, err := js.StreamInfo("TIER0_SOURCE_RAW")
	require.NoError(t, err)
	require.Zero(t, info.State.Msgs, "legacy ingress must not overtake unacknowledged durable data")
	pending, err := w.durableSamples.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.NoError(t, pending[0].AckSync())
	publish()
	check("TIER0_SOURCE_RAW", "")
	require.NoError(t, js.PurgeStream("TIER0_SOURCE_RAW"))
	require.NoError(t, store.UnsDB().Create(&repo.StreamReleaseIntent{Identity: "new-generation", StreamID: stream.ID, VersionID: version.ID}).Error)
	require.NoError(t, store.UnsDB().Create(&repo.StreamRolloutBinding{Identity: "new-generation", Generation: "new", SourceID: source.ID, StreamID: stream.ID, VersionID: version.ID, EntryID: "entry", Active: true}).Error)
	publish()
	check("TIER0_SOURCE_RAW", "new-generation")
	_, err = r.DisableStream(ctx, stream.ID, stream.Revision, false)
	require.NoError(t, err)
	publish()
	check("TIER0_SOURCE_RAW", "new-generation")
	require.Equal(t, 4, observed)
}

func TestMappedWindowDeduplicatesAmbiguousAck(t *testing.T) {
	conn, js := programTestNATS(t)
	w := &Worker{connection: conn, ingressJS: js}
	now := time.Now()
	messages := make([]mappedPublication, 4)
	for i := range messages {
		messages[i] = mappedPublication{id: strconv.Itoa(i + 1), data: []byte{byte(i)}, deadline: now.Add(time.Minute)}
	}
	const subject = "tier0.raw.source.1"
	_, err := js.Publish(subject, messages[0].data, nats.MsgId(messages[0].id))
	require.NoError(t, err)
	observed := 0
	confirmed, err := w.publishMappedWindow(context.Background(), subject, messages, func(int64) { observed++ })
	require.NoError(t, err)
	require.Equal(t, len(messages), confirmed)
	require.Equal(t, len(messages), observed)
	info, err := js.StreamInfo("TEST_RAW")
	require.NoError(t, err)
	require.EqualValues(t, len(messages), info.State.Msgs)
	for i, message := range messages {
		m, err := js.GetMsg("TEST_RAW", uint64(i+1))
		require.NoError(t, err)
		require.Equal(t, message.data, m.Data)
	}
}

func TestMappedWindowWaitsForCommittedCapacity(t *testing.T) {
	for _, tc := range []struct {
		name              string
		maxMsgs, maxBytes int64
	}{
		{"messages", 4, 1 << 20},
		{"bytes", 100, 1600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, js := programTestNATS(t)
			require.NoError(t, js.DeleteStream("TEST_RAW"))
			const stream, subject = "TIER0_SOURCE_RAW", "tier0.raw.source.1"
			_, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, MaxMsgs: tc.maxMsgs, MaxBytes: tc.maxBytes, Discard: nats.DiscardOld})
			require.NoError(t, err)
			sub, err := js.PullSubscribe(subject, "tier0-source-raw-v1", nats.ManualAck(), nats.AckExplicit())
			require.NoError(t, err)
			w := &Worker{connection: conn, ingressJS: js}
			messages := make([]mappedPublication, 18)
			for i := range messages {
				messages[i] = mappedPublication{id: strconv.Itoa(i + 1), data: make([]byte, 350), deadline: time.Now().Add(10 * time.Second)}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- w.publishOPCUAWindow(ctx, subject, messages, func(int64) {}) }()
			require.Eventually(t, func() bool {
				info, err := js.ConsumerInfo(stream, "tier0-source-raw-v1")
				return err == nil && info.NumPending >= 2
			}, time.Second, 5*time.Millisecond)
			first, err := sub.Fetch(1, nats.MaxWait(time.Second))
			require.NoError(t, err)
			time.Sleep(50 * time.Millisecond) // A delivered, unacknowledged message still occupies capacity.
			info, err := js.StreamInfo(stream)
			require.NoError(t, err)
			require.EqualValues(t, 1, info.State.FirstSeq)
			require.Less(t, info.State.Msgs, uint64(len(messages)))
			require.Equal(t, messages[0].id, first[0].Header.Get(nats.MsgIdHdr))
			require.NoError(t, first[0].AckSync())
			for _, message := range messages[1:] {
				items, err := sub.Fetch(1, nats.MaxWait(time.Second))
				require.NoError(t, err)
				require.Equal(t, message.id, items[0].Header.Get(nats.MsgIdHdr))
				require.NoError(t, items[0].AckSync())
			}
			require.NoError(t, <-done)
		})
	}
}

func TestMappedCapacityProtectsDelayedHeadAfterLaterACKs(t *testing.T) {
	conn, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	const stream, subject = "TIER0_SOURCE_RAW", "tier0.raw.source.1"
	_, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, MaxMsgs: 8, MaxBytes: 1 << 20})
	require.NoError(t, err)
	sub, err := js.PullSubscribe(subject, "tier0-source-raw-v1", nats.ManualAck(), nats.AckExplicit())
	require.NoError(t, err)
	for i := range 8 {
		_, err := js.Publish(subject, []byte{byte(i)})
		require.NoError(t, err)
	}
	start, err := sub.Fetch(8, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.NoError(t, start[0].NakWithDelay(200*time.Millisecond))
	for _, msg := range start[1:] {
		require.NoError(t, msg.AckSync())
	}
	w := &Worker{connection: conn, ingressJS: js}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- w.publishOPCUAWindow(ctx, subject, []mappedPublication{{id: "next", data: []byte{8}, deadline: time.Now().Add(time.Minute)}}, func(int64) {})
	}()
	select {
	case err := <-done:
		t.Fatalf("evicted pending head after later ACKs: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	head, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, []byte{0}, head[0].Data)
	require.NoError(t, head[0].AckSync())
	require.NoError(t, <-done)
	next, err := sub.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Equal(t, []byte{8}, next[0].Data)
}

// Lose one real server acknowledgment after persistence. The client cannot
// distinguish this from a timeout before storage and must retry the same ID.
type lostMappedAck struct {
	nats.JetStreamContext
	lost           bool
	firstPublishes int
}

func (j *lostMappedAck) PublishAsync(subject string, data []byte, opts ...nats.PubOpt) (nats.PubAckFuture, error) {
	if !j.lost {
		return nil, nats.ErrTimeout
	}
	return j.JetStreamContext.PublishAsync(subject, data, opts...)
}

func (j *lostMappedAck) Publish(subject string, data []byte, opts ...nats.PubOpt) (*nats.PubAck, error) {
	ack, err := j.JetStreamContext.Publish(subject, data, opts...)
	if string(data) == "first" {
		j.firstPublishes++
	}
	if err == nil && !j.lost && string(data) == "second" {
		j.lost = true
		return nil, nats.ErrTimeout
	}
	return ack, err
}

func TestMappedWindowRetainsUnconfirmedSuffixAcrossTimeout(t *testing.T) {
	conn, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	const stream, subject = "TIER0_SOURCE_RAW", "tier0.raw.source.10"
	_, err := js.AddStream(&nats.StreamConfig{Name: stream, Subjects: []string{subject}, MaxMsgs: 100, MaxBytes: 1 << 20, Duplicates: time.Minute})
	require.NoError(t, err)
	_, err = js.AddConsumer(stream, &nats.ConsumerConfig{Durable: "tier0-source-raw-v1", AckPolicy: nats.AckExplicitPolicy})
	require.NoError(t, err)
	broker := &lostMappedAck{JetStreamContext: js}
	w := &Worker{connection: conn, ingressJS: broker}
	var messages []mappedPublication
	for i, value := range []string{"first", "second", "third"} {
		messages = append(messages, mappedPublication{id: strconv.Itoa(i + 1), data: []byte(value), deadline: time.Now().Add(time.Minute), receivedAt: int64(i + 1)})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var observed []int64
	require.NoError(t, w.publishOPCUAWindow(ctx, subject, messages, func(at int64) { observed = append(observed, at) }))
	require.True(t, broker.lost)
	require.Equal(t, 1, broker.firstPublishes)
	require.Equal(t, []int64{1, 2, 3}, observed)
	info, err := js.StreamInfo(stream)
	require.NoError(t, err)
	require.EqualValues(t, 3, info.State.Msgs)
	for i, message := range messages {
		m, err := js.GetMsg(stream, uint64(i+1))
		require.NoError(t, err)
		require.Equal(t, message.data, m.Data)
	}
}

// A nearly full stream can evict acknowledged history while a slow consumer
// still owns its tail. Keep exact credited bytes even with one PubAck per frame.
func TestMappedCreditsCoverRetainedHistoryAcrossSmallWindows(t *testing.T) {
	g := mappedRawCapacity{retentionBytes: 1 << 20}
	for seq := uint64(1); seq <= 1024; seq++ {
		g.remember(mappedStoredWindow{first: seq, last: seq, payloadBytes: 1024})
	}
	var credit int64
	for _, w := range g.recent {
		if w.first >= 65 && w.last <= 960 {
			credit += w.payloadBytes
		}
	}
	require.EqualValues(t, 896*1024, credit)
	// An interleaved publisher's unknown bytes do not become reclaim credit.
	g.remember(mappedStoredWindow{first: 1030, last: 1032, payloadBytes: 900})
	var last mappedStoredWindow
	for _, w := range g.recent {
		if w.last == 1032 {
			last = w
		}
	}
	require.EqualValues(t, 900, last.payloadBytes)
}
