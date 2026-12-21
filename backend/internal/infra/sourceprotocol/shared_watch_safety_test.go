package sourceprotocol

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

type rapidWatchDriver struct{}

func (rapidWatchDriver) Probe(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential) error {
	return nil
}

func (rapidWatchDriver) Discover(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, string) ([]sourcestream.NativeResource, error) {
	return nil, nil
}

func (rapidWatchDriver) Watch(ctx context.Context, _ int64, _ sourcestream.RuntimeSource, _ sourcestream.Credential, emit func(Input) error) error {
	sourcestream.ReportWatchReady(ctx, true)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := emit(Input{
			ResourceRef: "modbus:temperature",
			Data:        map[string]any{"values": []any{float64(1)}},
		}); err != nil {
			return err
		}
	}
}

func (rapidWatchDriver) Invoke(context.Context, int64, sourcestream.RuntimeSource, sourcestream.Credential, string, any) (any, error) {
	return nil, nil
}

// Regression: sharedSourceWatch must fence in-flight emit and readiness callbacks
// before returning to its caller so HTTP streaming handlers (e.g. ModbusRuntime.ServeHTTP)
// never experience post-return ResponseWriter races or SIGSEGV on Flush.
func TestSharedSourceWatchFencesCallbacksBeforeReturn(t *testing.T) {
	rt := New()
	rt.Register(sourcestream.ModbusTCP, rapidWatchDriver{})
	defer rt.Close()

	def := sourcestream.SourceDefinition{
		Name:            "Fence fixture",
		Protocol:        sourcestream.ModbusTCP,
		Endpoint:        "tcp://127.0.0.1:502",
		RuntimeLocation: "local",
		Modbus: &sourcestream.ModbusOptions{
			UnitID:         1,
			PollIntervalMs: 100,
			Ranges: []sourcestream.ModbusRange{
				{ID: "temperature", Table: "holding-register", Address: 0, Quantity: 1},
				{ID: "switch", Table: "coil", Address: 0, Quantity: 1},
			},
		},
	}

	for i := 0; i < 40; i++ {
		var returned atomic.Bool
		var postReturnCallbacks atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		observed := sourcestream.WithWatchObserver(ctx, func(bool) {
			if returned.Load() {
				postReturnCallbacks.Add(1)
			}
		})

		var emitted atomic.Int32
		err := rt.Watch(observed, int64(500+i), def, sourcestream.Credential{}, func(Input) error {
			if returned.Load() {
				postReturnCallbacks.Add(1)
			}
			if emitted.Add(1) == 1 {
				cancel()
				// Briefly hold the callback active while cancellation tears down the caller.
				time.Sleep(time.Millisecond)
			}
			return nil
		})
		returned.Store(true)
		cancel()
		require.Error(t, err)
		time.Sleep(2 * time.Millisecond)
		require.Zero(t, postReturnCallbacks.Load(), "callbacks must not execute after Watch returns (iteration %d)", i)
	}
}

// Regression: parseGroupCEMI must require pos+8+npdu bytes before slicing tpdu,
// rejecting truncated frames on tight buffers without panicking or reading stale bytes.
func TestParseGroupCEMIRejectsTruncatedNPDUWithoutPanic(t *testing.T) {
	// cEMI L_Data.ind (0x29), addInfoLen=0 -> pos=2.
	// Bytes [2..8]: ctrl1, ctrl2 (group bit 0x80), src(2), dst(2), npdu=2.
	// pos+7+npdu = 11 bytes (missing the last octet needed by data[pos+7:pos+8+npdu]).
	truncated := make([]byte, 11)
	truncated[0] = knxCemiLDataInd
	truncated[1] = 0
	truncated[2+1] = 0x80 // group destination
	truncated[2+6] = 2    // npdu = 2 requires 12 total bytes (pos+8+npdu)

	require.NotPanics(t, func() {
		_, _, _, _, _, ok := parseGroupCEMI(truncated)
		require.False(t, ok, "truncated cEMI frame must be rejected cleanly")
	})

	// Valid 1-byte (6-bit payload in APCI low bits): npdu=1 -> needs pos+8+1 = 11 bytes.
	shortValid := []byte{
		knxCemiLDataInd, 0x00,
		0xBC, 0xE0, // ctrl1, ctrl2 (group)
		0x11, 0x01, // src
		0x08, 0x01, // dst
		0x01,       // npdu = 1
		0x00, 0x81, // tpci=0, apci=write (2), low=1
	}
	src, dst, apci, payload, group, ok := parseGroupCEMI(shortValid)
	require.True(t, ok)
	require.True(t, group)
	require.Equal(t, uint16(0x1101), src)
	require.Equal(t, uint16(0x0801), dst)
	require.Equal(t, knxAPCIGroupWrite, apci)
	require.Equal(t, []byte{1}, payload)

	// Valid multi-byte payload: npdu=2 -> needs pos+8+2 = 12 bytes.
	longValid := []byte{
		knxCemiLDataInd, 0x00,
		0xBC, 0xE0,
		0x11, 0x01,
		0x08, 0x01,
		0x02,             // npdu = 2
		0x00, 0x80, 0x42, // tpci=0, apci=write (2), payload=0x42
	}
	_, _, apci, payload, group, ok = parseGroupCEMI(longValid)
	require.True(t, ok)
	require.True(t, group)
	require.Equal(t, knxAPCIGroupWrite, apci)
	require.Equal(t, []byte{0x42}, payload)
}
