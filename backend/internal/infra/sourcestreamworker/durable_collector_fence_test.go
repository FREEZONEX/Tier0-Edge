package sourcestreamworker

import (
	"context"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestSourceIngressSwitchWaitsForOtherQueue(t *testing.T) {
	_, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	_, err := js.AddStream(&nats.StreamConfig{Name: "TIER0_SOURCE_RAW", Subjects: []string{"tier0.raw.source.*"}, Storage: nats.FileStorage})
	require.NoError(t, err)
	legacy, err := js.PullSubscribe("tier0.raw.source.*", "tier0-source-raw-v1", nats.BindStream("TIER0_SOURCE_RAW"), nats.ManualAck(), nats.AckExplicit())
	require.NoError(t, err)
	require.NoError(t, ensureDurableCollectorStream(t.Context(), js, 10, 1<<20))
	require.NoError(t, ensurePartitionedCollectorStream(t.Context(), js, 10, 1<<20))
	durable, err := openDurableCollectorConsumer(t.Context(), js)
	require.NoError(t, err)
	w := &Worker{ingressJS: js}
	_, err = js.Publish("tier0.raw.source.1", []byte("old"))
	require.NoError(t, err)
	messages, err := legacy.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	acquired := make(chan func(), 1)
	failures := make(chan error, 1)
	go func() {
		release, err := w.guardSourceIngress(t.Context(), 1, true)
		if err != nil {
			failures <- err
			return
		}
		acquired <- release
	}()
	select {
	case <-acquired:
		t.Fatal("switch must wait for the unacknowledged legacy input")
	case err := <-failures:
		t.Fatal(err)
	case <-time.After(200 * time.Millisecond):
	}
	require.NoError(t, messages[0].AckSync())
	var release func()
	select {
	case release = <-acquired:
	case err := <-failures:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("switch did not resume after legacy acknowledgement")
	}
	_, err = js.Publish(durableCollectorSubjectPrefix+"1", []byte("new"))
	require.NoError(t, err)
	release()
	blocked, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	_, err = w.guardSourceIngress(blocked, 1, false)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	messages, err = durable.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.NoError(t, messages[0].AckSync())
	release, err = w.guardSourceIngress(t.Context(), 1, false)
	require.NoError(t, err)
	release()
	shard, err := openPartitionedCollectorConsumer(t.Context(), js, 3)
	require.NoError(t, err)
	subject, err := partitionedCollectorSubject(3, 1)
	require.NoError(t, err)
	_, err = js.Publish(subject, []byte("pending shard"))
	require.NoError(t, err)
	blockedShard, cancelShard := context.WithTimeout(t.Context(), 250*time.Millisecond)
	_, err = w.guardSourceIngress(blockedShard, 1, true)
	cancelShard()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	// The two V2 mappings share the same consumers. Runtime switching and
	// cold starts must remain live while point traffic continues; leaving V2
	// for an older queue still waits for all pending V2 data.
	for _, change := range [][2]int{{0, partitionedIngress}, {pointIngress, partitionedIngress}, {partitionedIngress, pointIngress}} {
		state := &sourceIngressState{mode: change[0]}
		require.NoError(t, w.switchSourceIngressMode(t.Context(), state, 1, change[1]))
		require.Equal(t, change[1], state.mode)
	}
	leavingV2, cancelLeave := context.WithTimeout(t.Context(), 150*time.Millisecond)
	err = w.switchSourceIngressMode(leavingV2, &sourceIngressState{mode: pointIngress}, 1, legacyIngress)
	cancelLeave()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	messages, err = shard.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.NoError(t, messages[0].AckSync())
	release, err = w.guardSourceIngress(t.Context(), 1, true)
	require.NoError(t, err)
	release()
}

func TestCollectorSourceDrainFenceWithRealJetStream(t *testing.T) {
	_, js := programTestNATS(t)
	require.NoError(t, js.DeleteStream("TEST_RAW"))
	_, err := js.AddStream(&nats.StreamConfig{Name: "TIER0_SOURCE_RAW", Subjects: []string{"tier0.raw.source.*"}, Storage: nats.FileStorage})
	require.NoError(t, err)
	legacy, err := js.PullSubscribe("tier0.raw.source.*", "tier0-source-raw-v1", nats.BindStream("TIER0_SOURCE_RAW"), nats.ManualAck(), nats.AckExplicit())
	require.NoError(t, err)
	require.NoError(t, ensureDurableCollectorStream(t.Context(), js, 10, 1<<20))
	require.NoError(t, ensurePartitionedCollectorStream(t.Context(), js, 10, 1<<20))
	durable, err := openDurableCollectorConsumer(t.Context(), js)
	require.NoError(t, err)
	checkLegacy := func(id int64, expected bool) {
		t.Helper()
		drained, err := legacyCollectorSourceDrained(t.Context(), js, id)
		require.NoError(t, err)
		require.Equal(t, expected, drained)
	}
	checkDurable := func(id int64, expected bool) {
		t.Helper()
		drained, err := durableCollectorSourceDrained(t.Context(), js, id)
		require.NoError(t, err)
		require.Equal(t, expected, drained)
	}
	checkLegacy(1, true)
	checkDurable(1, true)
	_, err = js.Publish("tier0.raw.source.1", []byte("old"))
	require.NoError(t, err)
	_, err = js.Publish("tier0.raw.source.2", []byte("other"))
	require.NoError(t, err)
	messages, err := legacy.Fetch(2, nats.MaxWait(time.Second))
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.NoError(t, messages[1].AckSync())
	checkLegacy(1, false)
	checkLegacy(2, false)
	checkLegacy(3, false)
	require.NoError(t, messages[0].AckSync())
	checkLegacy(1, true)
	checkLegacy(2, true)
	checkLegacy(3, true)
	_, err = js.Publish(durableCollectorSubjectPrefix+"1", []byte("durable"))
	require.NoError(t, err)
	checkDurable(1, false)
	checkDurable(2, true)
	messages, err = durable.Fetch(1, nats.MaxWait(time.Second))
	require.NoError(t, err)
	checkDurable(1, false)
	require.NoError(t, messages[0].AckSync())
	checkDurable(1, true)
}
