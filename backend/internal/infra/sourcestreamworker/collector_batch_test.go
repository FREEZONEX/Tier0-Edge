package sourcestreamworker

// 验证 RAW 在持久化前固定成员、字节上限及发布版本，并且 MQTT ACK 等待实际持久化。
import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
)

func TestCollectorInputPreservesSourceMessage(t *testing.T) {
	message := &sourcestream.SourceMessage{Topic: "factory/pump/telemetry", QoS: 2, Retain: true}
	input := sourcestream.SourceInput{ResourceRef: "mqtt:factory/pump/telemetry", ReceivedAt: 1234, Data: json.RawMessage(`{"value":7}`), Message: message}
	encoded, err := json.Marshal(collectorMember[sourcestream.SourceInput]{MessageID: "delivery", Input: input})
	require.NoError(t, err)
	var decoded collectorMember[collectorInput]
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, message, decoded.Input.Message)

	var raw sourcestream.RawInput
	require.NoError(t, json.Unmarshal([]byte(`{"messageId":"legacy","sourceId":1,"input":{"resourceRef":"mqtt:factory/pump/telemetry","data":{"value":7},"receivedAt":1234},"plans":[]}`), &raw))
	require.Nil(t, raw.Input.Message, "older RAW events remain compatible")
}

func TestCollectorEnvelopeSplitsBeforePublishAndPreservesIdentity(t *testing.T) {
	conn, _ := programTestNATS(t)
	w := &Worker{connection: conn, policy: messagePolicy{maxAge: time.Hour}}
	ref := sourcestream.ExecutionRef{SourceID: 1, StreamID: 2, VersionID: 3, EntryID: "collect", SourceRevision: 1}
	next := ref
	next.RolloutBindingIdentity = "new"
	custom := ref
	custom.EntryID = "custom"
	refs := []sourcestream.ExecutionRef{ref, ref, next, custom, ref, ref, ref}
	policy := map[sourcestream.ExecutionRef]int{ref: sourcestream.MaxRawSampleWindowSize, next: sourcestream.MaxRawSampleWindowSize}
	large := strings.Repeat("a", int(conn.MaxPayload()/2))
	inputs := make([]sourcestream.RawInput, len(refs))
	for i, r := range refs {
		at := time.Now().UnixMilli() + int64(i) - 10
		inputs[i] = sourcestream.RawInput{MessageID: w.policy.newRawID(at), SourceID: 1, Plans: []sourcestream.ExecutionRef{r}, Input: sourcestream.SourceInput{ResourceRef: "opcua:a", ReceivedAt: at, Data: json.Number("9007199254740993")}}
		if i == 4 || i == 5 {
			inputs[i].Input.Data = large
		}
	}
	msgs, err := w.packCollectorInputs(inputs, policy)
	require.NoError(t, err)
	require.Len(t, msgs, 5)
	var pos int
	for _, m := range msgs {
		require.LessOrEqual(t, int64(len(m.data)+256), conn.MaxPayload())
		msg := nats.NewMsg("tier0.raw.source.1")
		msg.Data = m.data
		msg.Header.Set(nats.MsgIdHdr, m.id)
		if !startsCollectorBatch(msg) {
			single, err := decodeRaw(msg)
			require.NoError(t, err)
			require.Equal(t, custom, single.Plans[0])
			require.Equal(t, inputs[pos].MessageID, single.MessageID)
			pos++
			continue
		}
		_, err := decodeRaw(msg)
		require.ErrorIs(t, err, errCollectorEnvelope)
		envelope, err := decodeCollectorBatch(msg)
		require.NoError(t, err)
		var latest int64
		for _, member := range envelope.Members {
			expected := inputs[pos]
			require.Equal(t, expected.Plans, envelope.Plans)
			require.Equal(t, expected.MessageID, member.MessageID)
			data, err := json.Marshal(expected.Input.Data)
			require.NoError(t, err)
			require.Equal(t, string(data), string(member.Input.Data))
			latest = max(latest, repo.StreamRawExpiry(member.MessageID))
			pos++
		}
		require.Equal(t, latest, repo.StreamRawExpiry(envelope.MessageID))
	}
	require.Equal(t, len(inputs), pos)
	// A second standard target with a large fan-out restricts the shared
	// frame at publication; each target replays the very same member list.
	policy[next] = 1
	for i := range inputs[:2] {
		inputs[i].Plans = []sourcestream.ExecutionRef{ref, next}
	}
	bounded, err := w.packCollectorInputs(inputs[:2], policy)
	require.NoError(t, err)
	require.Len(t, bounded, 2)
	require.Equal(t, 1, bounded[0].members)
	require.Equal(t, 1, bounded[1].members)
}

func TestCollectorWindowMQTTWaitsForDurableResult(t *testing.T) {
	fail := errors.New("failed to persist")
	for _, publishErr := range []error{nil, fail} {
		t.Run(strconv.FormatBool(publishErr == nil), func(t *testing.T) {
			published := make(chan struct{})
			accepted := make(chan error, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := watchMappedWindows(ctx, func(ctx context.Context, emit func(sourcestream.SourceInput) error) error {
				var await func(context.Context) error
				for i := range 5 {
					err := emit(sourcestream.SourceInput{ResourceRef: "mqtt:factory", Data: i, DeferMQTTAcceptance: func(fn func(context.Context) error) { await = fn }})
					if err != nil {
						return err
					}
				}
				accepted <- await(ctx)
				return nil
			}, func(inputs []sourcestream.SourceInput) (int, error) {
				require.Len(t, inputs, 5)
				select {
				case <-accepted:
					t.Fatal("MQTT acknowledged before storage")
				default:
				}
				close(published)
				if publishErr != nil {
					return 0, publishErr
				}
				return len(inputs), nil
			}, sourcestream.MaxRawSampleWindowSize)
			require.ErrorIs(t, err, publishErr)
			<-published
			// Cancellation on a rejected window may wake the packet's waiter first.
			if publishErr == nil {
				require.NoError(t, <-accepted)
			} else {
				require.Error(t, <-accepted)
			}
		})
	}
}

func TestCollectorMQTTKeepsConfirmedPrefixOnSuffixFailure(t *testing.T) {
	persistErr := errors.New("second frame rejected")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	drained := make(chan struct{})
	var confirmations []func(context.Context) error
	err := watchMappedWindows(ctx, func(watchCtx context.Context, emit func(sourcestream.SourceInput) error) error {
		for range 4 {
			input := sourcestream.SourceInput{ResourceRef: "mqtt:plant", DeferMQTTAcceptance: func(f func(context.Context) error) { confirmations = append(confirmations, f) }, SynchronizeMQTTAcceptance: func() error {
				select {
				case <-drained:
					return persistErr
				case <-watchCtx.Done():
					return watchCtx.Err()
				}
			}}
			if err := emit(input); err != nil {
				return err
			}
		}
		for i, confirm := range confirmations {
			err := confirm(watchCtx)
			if i < 2 {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, persistErr)
			}
		}
		close(drained)
		return persistErr
	}, func(inputs []sourcestream.SourceInput) (int, error) { require.Len(t, inputs, 4); return 2, persistErr }, sourcestream.MaxRawSampleWindowSize)
	require.ErrorIs(t, err, persistErr)
}

func TestWatchMappedWindowsBackpressuresQueuedBytesWhilePersisting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	persistEntered := make(chan struct{})
	releasePersist := make(chan struct{})
	var emitted atomic.Int32
	var persisted atomic.Int32
	payload := strings.Repeat("x", 1<<20) // ~1 MiB per input

	const totalItems = 140
	done := make(chan error, 1)
	go func() {
		done <- watchMappedWindows(ctx, func(_ context.Context, emit func(sourcestream.SourceInput) error) error {
			for i := range totalItems {
				if err := emit(sourcestream.SourceInput{ResourceRef: "opcua:big", Data: payload, ReceivedAt: int64(i)}); err != nil {
					return err
				}
				emitted.Add(1)
			}
			return nil
		}, func(inputs []sourcestream.SourceInput) (int, error) {
			if persisted.Load() == 0 {
				close(persistEntered)
				<-releasePersist
			}
			persisted.Add(int32(len(inputs)))
			return len(inputs), nil
		}, partitionedIngressWindow)
	}()

	<-persistEntered
	// Give producer time to fill up to the byte budget while persist is blocked on batch 1.
	time.Sleep(150 * time.Millisecond)
	emittedWhileBlocked := emitted.Load()
	// Batch 1 (~31 MiB) + 1 pending (~1 MiB) + queue budget (<= 64 MiB) caps in-flight items well below totalItems.
	require.Less(t, emittedWhileBlocked, int32(105), "producer must be backpressured by queue byte budget while persist is blocked")
	close(releasePersist)
	require.NoError(t, <-done)
	require.Equal(t, int32(totalItems), persisted.Load())
}
