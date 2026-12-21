package profi

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"backend/internal/industrialread/wire"
)

const pnOpts = `{"deviceMac":"02:00:00:00:00:01","controllerMac":"02:00:00:00:00:02","frameIdentifier":32768,"inputBytes":40}`
const dpOpts = `{"masterAddress":2,"slaveAddress":3,"baudRate":187500,"inputBytes":2}`

func monitor(t *testing.T, protocol string) *Monitor {
	t.Helper()
	opts := pnOpts
	if protocol == DP {
		opts = dpOpts
	}
	m, err := New(protocol, protocol+"://local/lo", json.RawMessage(opts))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func points(addresses ...string) []wire.ScalarPoint {
	var out []wire.ScalarPoint
	for i, a := range addresses {
		out = append(out, wire.ScalarPoint{ID: string(rune('a' + i)), Address: a, Count: 1})
	}
	return out
}

func pnFrame() []byte {
	frame := make([]byte, 60)
	copy(frame, []byte{2, 0, 0, 0, 0, 2, 2, 0, 0, 0, 0, 1, 0x88, 0x92, 0x80, 0, 0xff, 0xfe, 0x80, 0x41, 0x20, 0, 0, 0x80})
	frame[57] = 1
	frame[58] = 0x35
	return frame
}

func TestPROFINETInput(t *testing.T) {
	m := monitor(t, PN)
	frame := pnFrame()
	tagged := append(append([]byte{}, frame[:12]...), 0x81, 0, 0xa0, 0)
	tagged = append(tagged, frame[12:]...)
	for _, f := range [][]byte{frame, tagged} {
		data, err := m.profinet(f)
		if err != nil {
			t.Fatal(err)
		}
		values, err := m.decode(data, points("0:2:int16", "3:7:float32", "0:2:bit7"))
		if err != nil || values[PN+":a"] != int16(-2) || values[PN+":b"] != float32(10) || values[PN+":c"] != true {
			t.Fatal(values, err)
		}
	}
	for _, i := range []int{0, 6, 12, 14, 58, 59} {
		f := pnFrame()
		f[i] ^= 1
		if d, _ := m.profinet(f); d != nil {
			t.Fatalf("accepted mutation at %d", i)
		}
	}
	for i := 0; i < len(frame); i++ {
		if d, _ := m.profinet(frame[:i]); d != nil {
			t.Fatal("accepted truncated frame")
		}
	}
	data, _ := m.profinet(frame)
	data[7] = 0
	if v, e := m.decode(data, points("0:2:int16", "3:7:float32")); v != nil || !errors.Is(e, ErrQuality) {
		t.Fatal("published partial input")
	}
}

var dpFrame = []byte{0x68, 5, 5, 0x68, 2, 3, 8, 0, 42, 55, 0x16}

func TestPROFIBUSInput(t *testing.T) {
	m := monitor(t, DP)
	for i := 0; i < len(dpFrame); i++ {
		d, rest, e := m.dpInput(dpFrame[:i])
		if d != nil || e != nil {
			t.Fatal("partial frame accepted")
		}
		d, _, e = m.dpInput(append(rest, dpFrame[i:]...))
		v, err := m.decode(d, points("0:uint16"))
		if e != nil || err != nil || v[DP+":a"] != uint16(42) {
			t.Fatal(i, v, e, err)
		}
	}
	// Unrelated slave, reversed direction, SAP extension and a corrupted frame.
	buf := []byte{0xdc, 1, 2, 0xe5, 0x68, 5, 5, 0x68, 2, 4, 8, 0, 42, 56, 0x16, 0x68, 5, 5, 0x68, 3, 2, 0x5d, 0, 42, 140, 0x16, 0x68, 5, 5, 0x68, 130, 131, 8, 0, 42, 55, 0x16}
	for i := range dpFrame {
		f := append([]byte{}, dpFrame...)
		f[i] ^= 1
		if d, _, _ := m.dpInput(f); d != nil {
			t.Fatalf("accepted mutation at %d", i)
		}
	}
	buf = append(buf, 0x68, 5, 5, 0x68, 2, 3, 8, 0, 42, 54, 0x16)
	if d, _, e := m.dpInput(append(buf, dpFrame...)); e != nil || len(d) != 2 || d[1] != 42 {
		t.Fatal(d, e)
	}
	if _, _, e := m.dpInput([]byte{0x68, 5, 5, 0x68, 2, 3, 10, 0, 42, 57, 0x16}); !errors.Is(e, ErrQuality) {
		t.Fatal("diagnostic response accepted")
	}
	m.inputBytes = 8
	if d, _, e := m.dpInput([]byte{0xa2, 2, 3, 8, 1, 2, 3, 4, 5, 6, 7, 8, 49, 0x16}); e != nil || len(d) != 8 {
		t.Fatal(d, e)
	}
}

func TestMonitorRestrictions(t *testing.T) {
	t.Setenv("TIER0_SOURCE_PROFINET_INTERFACES", "")
	t.Setenv("TIER0_SOURCE_PROFIBUS_DIR", "")
	for _, protocol := range []string{PN, DP} {
		m := monitor(t, protocol)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err := m.Read(ctx, nil)
		cancel()
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
		raw := pnOpts
		if protocol == DP {
			raw = dpOpts
		}
		for _, ep := range []string{protocol + "://remote/lo", protocol + "://local/../lo", protocol + "://local/lo#", "tcp://localhost:502"} {
			if _, err := New(protocol, ep, []byte(raw)); err == nil {
				t.Fatal(ep)
			}
		}
		for _, opts := range []string{raw[:len(raw)-1] + `,"points":[]}`, raw[:len(raw)-1] + `,"operationTimeoutMs":-1}`, "{}", "null"} {
			if _, err := New(protocol, protocol+"://local/lo", []byte(opts)); err == nil {
				t.Fatal(opts)
			}
		}
	}
	for _, a := range []string{"0:1:uint16", "0:40:uint16", "0:2:bit8", "0:uint16"} {
		if e := monitor(t, PN).Validate(points(a)); e == nil {
			t.Fatal(a)
		}
	}
	for _, a := range []string{"1:uint16", "-1:uint8", "0:1:uint8", "0:float64"} {
		if e := monitor(t, DP).Validate(points(a)); e == nil {
			t.Fatal(a)
		}
	}
}
