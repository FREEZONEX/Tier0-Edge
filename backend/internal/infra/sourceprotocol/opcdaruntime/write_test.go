package opcdaruntime

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type writeFakeSession struct {
	writeCalls int
	closed     int
}

func (*writeFakeSession) Read(context.Context, []string) ([]Reading, error) {
	return nil, errors.New("read not used")
}

func (s *writeFakeSession) Write(_ context.Context, ids []string, _ []any) ([]WriteResult, error) {
	s.writeCalls++
	return nil, errors.New("write failed")
}

func (s *writeFakeSession) Close(context.Context) { s.closed++ }

func TestWriteRejectsInvalidRequestsAndDoesNotRetry(t *testing.T) {
	client := &Client{}
	if _, err := client.Write(context.Background(), nil, nil); err == nil {
		t.Fatal("empty write accepted")
	}
	if _, err := client.Write(context.Background(), []string{"a"}, []any{nil}); err == nil {
		t.Fatal("nil value accepted")
	}
	if _, err := client.Write(context.Background(), []string{"a"}, []any{map[string]any{}}); err == nil {
		t.Fatal("unsupported value accepted")
	}
	client.Close(context.Background())
	if _, err := client.Write(context.Background(), []string{"a"}, []any{1}); err == nil {
		t.Fatal("closed client accepted write")
	}

	fake := &writeFakeSession{}
	m := newManager(func(context.Context, Config) (session, error) { return fake, nil })
	if _, err := m.Write(context.Background(), 1, Config{Host: "device"}, []string{"a"}, []any{1}); err == nil {
		t.Fatal("expected write transport error")
	}
	if fake.writeCalls != 1 || fake.closed != 1 {
		t.Fatalf("write must run once and discard failed connection: calls=%d closed=%d", fake.writeCalls, fake.closed)
	}
	m.Close()
}

func TestVariantForValue(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value any
		vt    uint16
	}{
		{"bool", true, uint16(11)},
		{"string", "abc", uint16(8)},
		{"integer", int32(42), uint16(3)},
		{"integral float", float64(42), uint16(3)},
		{"fractional float", 42.5, uint16(5)},
		{"float32", float32(42.5), uint16(4)},
		{"explicit R8 integral", R8Value(42), uint16(5)},
		{"uint8", uint8(255), uint16(17)},
		{"uint16", uint16(65535), uint16(18)},
		{"uint32", uint32(3000000000), uint16(19)},
		{"uint64", uint64(1 << 40), uint16(21)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			variant, err := variantForValue(tc.value)
			if err != nil || variant == nil || variant.VT != tc.vt {
				t.Fatalf("variant = %+v, err=%v", variant, err)
			}
		})
	}
	variant, err := variantForValue(int32(-7))
	if err != nil || !reflect.DeepEqual(variant.VarUnion.GetValue(), int32(-7)) {
		t.Fatalf("integer union = %+v, err=%v", variant, err)
	}
	unsigned, err := variantForValue(uint32(3000000000))
	if err != nil || !reflect.DeepEqual(unsigned.VarUnion.GetValue(), uint32(3000000000)) {
		t.Fatalf("uint32 union = %+v, err=%v", unsigned, err)
	}
}

func TestBrowseRejectsClosedClientAndLongBranch(t *testing.T) {
	client := &Client{}
	if _, err := client.Browse(context.Background(), string(make([]byte, 1025)), ""); err == nil {
		t.Fatal("oversized branch accepted")
	}
	client.Close(context.Background())
	if _, err := client.Browse(context.Background(), "", ""); err == nil {
		t.Fatal("closed client accepted browse")
	}
}
