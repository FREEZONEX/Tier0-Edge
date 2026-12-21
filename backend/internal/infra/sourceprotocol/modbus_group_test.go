package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"context"
	"github.com/simonvetter/modbus"
	"github.com/stretchr/testify/require"
	"io"
	"log"
	"net"
	"testing"
	"time"
)

func TestModbusReadLengths(t *testing.T) {
	one, two := 1, 2
	ranges := []sourcestream.ModbusRange{
		{Table: "holding-register", Address: 0, Quantity: 124},
		{Table: "holding-register", Address: 124, Quantity: 1, UnitID: &one},
		{Table: "holding-register", Address: 125, Quantity: 1},
		{Table: "holding-register", Address: 126, Quantity: 1, UnitID: &two},
		{Table: "holding-register", Address: 128, Quantity: 1, UnitID: &two},
		{Table: "coil", Address: 129, Quantity: 1998, UnitID: &two},
		{Table: "coil", Address: 2127, Quantity: 2, UnitID: &two},
		{Table: "coil", Address: 2129, Quantity: 1, UnitID: &two},
	}
	require.Equal(t, []int{2, 0, 1, 1, 1, 2, 0, 1}, modbusReadLengths(ranges, 1))
}

type shortRangeController struct {
	multiUnitFixture
	requests chan [2]uint16
}

func (c *shortRangeController) HandleHoldingRegisters(r *modbus.HoldingRegistersRequest) ([]uint16, error) {
	c.requests <- [2]uint16{r.Addr, r.Quantity}
	if r.Quantity > 1 {
		return nil, modbus.ErrIllegalDataAddress
	}
	return []uint16{100 + r.Addr}, nil
}

func TestModbusWatchSplitsRejectedRangeOnce(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	endpoint := "tcp://" + listener.Addr().String()
	require.NoError(t, listener.Close())
	fixture := &shortRangeController{requests: make(chan [2]uint16, 10)}
	server, err := modbus.NewServer(&modbus.ServerConfiguration{URL: endpoint, Timeout: time.Second, MaxClients: 2, Logger: log.New(io.Discard, "", 0)}, fixture)
	require.NoError(t, err)
	require.NoError(t, server.Start())
	t.Cleanup(func() { require.NoError(t, server.Stop()) })
	def := sourcestream.SourceDefinition{Protocol: sourcestream.ModbusTCP, Endpoint: endpoint, Modbus: &sourcestream.ModbusOptions{UnitID: 1, PollIntervalMs: 100, Ranges: []sourcestream.ModbusRange{
		{ID: "p", Table: "holding-register", Address: 0, Quantity: 1},
		{ID: "q", Table: "holding-register", Address: 1, Quantity: 1},
	}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var inputs []Input
	runtime := New()
	runtime.Register(sourcestream.ModbusTCP, ModbusDriver{})
	t.Cleanup(runtime.Close)
	err = runtime.Watch(ctx, 17, def, sourcestream.Credential{}, func(in Input) error {
		inputs = append(inputs, in)
		if len(inputs) == 4 {
			return io.EOF
		}
		return nil
	})
	require.ErrorIs(t, err, io.EOF)
	require.Len(t, inputs, 4)
	for i, in := range inputs {
		require.Equal(t, []string{"modbus:p", "modbus:q"}[i%2], in.ResourceRef)
		require.Equal(t, []any{float64(100 + i%2)}, in.Data.(map[string]any)["values"])
	}
	require.Len(t, fixture.requests, 5)
	for _, expected := range [][2]uint16{{0, 2}, {0, 1}, {1, 1}, {0, 1}, {1, 1}} {
		require.Equal(t, expected, <-fixture.requests)
	}
}
