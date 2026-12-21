package evdev

import (
	"context"
	"encoding/binary"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"
)

func TestUSBIdentity(t *testing.T) {
	dir := t.TempDir()
	attr := func(n, s string) {
		p := filepath.Join(dir, "device", n)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0644); err != nil {
			t.Fatal(err)
		}
	}
	attr("id/bustype", "0003")
	attr("id/vendor", "1234")
	attr("id/product", "5678")
	attr("phys", "usb-1/input0")
	attr("capabilities/key", "10000004")
	d, ok := describe(dir)
	if !ok {
		t.Fatal("missing USB keyboard")
	}
	attr("name", "another label")
	same, _ := describe(dir)
	if d.Key != same.Key {
		t.Fatal("label changed identity")
	}
	attr("phys", "usb-2/input0")
	other, _ := describe(dir)
	if other.Key == d.Key {
		t.Fatal("port collision")
	}
	attr("id/bustype", "0005")
	if _, ok := describe(dir); ok {
		t.Fatal("Bluetooth accepted")
	}
	attr("id/bustype", "0003")
	attr("capabilities/key", "1")
	if _, ok := describe(dir); ok {
		t.Fatal("pointer accepted")
	}
}
func TestReadScanAndCancel(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lines := make(chan string, 4)
	done := make(chan error, 1)
	go func() { done <- Read(ctx, r, func(s string) error { lines <- s; return nil }) }()
	key := func(code uint16, v uint32) {
		event := make([]byte, int(unsafe.Sizeof(unix.Timeval{}))+8)
		b := event[len(event)-8:]
		binary.NativeEndian.PutUint16(b, 1)
		binary.NativeEndian.PutUint16(b[2:], code)
		binary.NativeEndian.PutUint32(b[4:], v)
		if _, err := w.Write(event); err != nil {
			t.Fatal(err)
		}
	}
	key(11, 1)
	key(11, 1)
	key(42, 1)
	key(30, 1)
	key(42, 0)
	key(28, 1)
	select {
	case line := <-lines:
		if line != "00A" {
			t.Fatal(line)
		}
	case <-time.After(time.Second):
		t.Fatal("no scan")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("idle read did not cancel")
	}
}
func TestDiscardInvalidFrames(t *testing.T) {
	var f scannerFrame
	for i := 0; i < 4097; i++ {
		f.key(2, 1)
	}
	if f.key(28, 1) != "" {
		t.Fatal("truncated scan")
	}
	f.key(30, 1)
	f.key(100, 1)
	if f.key(28, 1) != "" {
		t.Fatal("invalid scan")
	}
	f.key(2, 1)
	if f.key(28, 1) != "1" {
		t.Fatal("failed to recover")
	}
}
