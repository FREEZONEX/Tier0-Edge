package ethercat

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"backend/internal/industrialread/wire"
	"github.com/stretchr/testify/require"
)

func TestSDOWidthsAndValues(t *testing.T) {
	for _, tc := range []struct {
		kind, raw string
		want      any
	}{
		{"bool", "00", false}, {"bool", "01", true},
		{"uint8", "ff", uint8(255)}, {"int8", "ff", int8(-1)},
		{"uint16", "010a", uint16(2561)}, {"int16", "0080", int16(-32768)},
		{"uint32", "78563412", uint32(0x12345678)}, {"int32", "feffffff", int32(-2)},
		{"uint64", "ffffffffffffffff", "18446744073709551615"},
		{"int64", "0000000000000080", "-9223372036854775808"},
		{"float32", "0000c0bf", -1.5}, {"float64", "0000000000000440", 2.5},
		{"bool", "02", nil}, {"uint16", "01", nil}, {"int8", "0100", nil},
		{"float32", "0000c07f", nil}, {"float64", "000000000000f07f", nil},
	} {
		raw, err := hex.DecodeString(tc.raw)
		require.NoError(t, err)
		got, err := decode(tc.kind, raw)
		if tc.want == nil {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, tc.want, got)
	}
}

func TestSDOAddress(t *testing.T) {
	d := driver{}
	for _, address := range []string{"0:0x0001:0:bool", "65534:0xFfff:255:int64"} {
		require.NoError(t, d.Validate(wire.Point{Address: address, Count: 1}))
	}
	for _, address := range []string{"0:0x1000:0", "01:0x1000:0:uint32", "65535:0x1000:0:uint32", "0:0x0000:0:uint32",
		"0:0x10000:0:uint32", "0:0x1000:256:uint32", "-1:0x1000:0:uint32", "0:0x1000:0:bytes", "0:0x1000:0:uint32;id"} {
		require.Error(t, d.Validate(wire.Point{Address: address, Count: 1}))
	}
}

func TestUploadCommand(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("IgH runs on Linux")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	// A test executable verifies the exact invocation and preserves binary stdout.
	const fixture = `#!/bin/sh
case "$*" in
  "-m 7 master") exit 0;;
  "-m 7 -p 10 -t octet_string upload 0x6000 1") printf '\001\012';;
  "-m 7 -p 10 -t octet_string upload 0x6000 2") exec /bin/sleep 10;;
  *) echo "private host diagnostic" >&2; exit 1;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ethercat"), []byte(fixture), 0700))
	require.NoError(t, Probe(t.Context(), "ethercat://local/7"))
	require.ErrorIs(t, Probe(t.Context(), "ethercat://local/8"), ErrUnavailable)
	read := func(ctx context.Context, address string) (any, error) {
		return driver{}.Read(ctx, "ethercat://local/7", wire.Point{Address: address, Count: 1})
	}
	v, err := read(t.Context(), "10:0x6000:1:uint16")
	require.NoError(t, err)
	require.Equal(t, uint16(2561), v)
	_, err = read(t.Context(), "10:0x6000:3:uint16")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private host")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = read(ctx, "10:0x6000:2:uint16")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = read(t.Context(), "10:0x6000:1:uint16")
	require.NoError(t, err)
}
