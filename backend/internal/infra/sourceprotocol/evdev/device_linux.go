// Package evdev reads a selected USB keyboard-mode scanner through Linux input events.
package evdev

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

type Device struct {
	Key, Label string
	path       string
}

func describe(sys string) (Device, bool) {
	attr := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(sys, "device", name))
		return strings.TrimSpace(string(b))
	}
	if attr("id/bustype") != "0003" {
		return Device{}, false
	}
	// The low word of the sysfs key bitmap contains KEY_1 and KEY_ENTER.
	words := strings.Fields(attr("capabilities/key"))
	if len(words) == 0 {
		return Device{}, false
	}
	keys, err := strconv.ParseUint(words[len(words)-1], 16, 64)
	if err != nil || keys&(1<<28) == 0 || keys&(1<<2) == 0 {
		return Device{}, false
	}
	phys, vendor, product := attr("phys"), attr("id/vendor"), attr("id/product")
	if phys == "" || vendor == "" || product == "" {
		return Device{}, false
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join([]string{"linux", phys, vendor, product, attr("uniq")}, "\x00"))))
	name := attr("name")
	if name == "" {
		name = "USB HID"
	}
	return Device{Key: "usb-hid://device/" + key, Label: name + " · " + key[:8]}, true
}

func List(ctx context.Context) ([]Device, error) {
	entries, err := os.ReadDir("/dev/input")
	if err != nil {
		return nil, err
	}
	devices := map[string]Device{}
	counts := map[string]int{}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "event") {
			continue
		}
		if _, err := strconv.ParseUint(name[5:], 10, 32); err != nil {
			continue
		}
		path := filepath.Join("/dev/input", name)
		var st unix.Stat_t
		if unix.Lstat(path, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
			continue
		}
		d, ok := describe(sysDevice(uint64(st.Rdev)))
		if !ok {
			continue
		}
		d.path = path
		counts[d.Key]++
		devices[d.Key] = d
	}
	result := []Device{}
	for key, d := range devices {
		if counts[key] == 1 {
			result = append(result, d)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Label < result[j].Label })
	return result, nil
}

func sysDevice(dev uint64) string {
	return fmt.Sprintf("/sys/dev/char/%d:%d", unix.Major(dev), unix.Minor(dev))
}

func (d Device) Open() (*os.File, error) {
	file, err := os.OpenFile(d.path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	// Recheck the opened node: event numbers may be reused following unplug.
	st, err := file.Stat()
	if err == nil && st.Mode()&os.ModeCharDevice != 0 {
		current, ok := describe(sysDevice(uint64(st.Sys().(*syscall.Stat_t).Rdev)))
		if ok && d.Key == current.Key {
			return file, nil
		}
	}
	file.Close()
	return nil, errors.New("USB scanner changed during selection")
}

func Read(ctx context.Context, file *os.File, emit func(string) error) error {
	stop := context.AfterFunc(ctx, func() { file.Close() })
	defer stop()
	// evdev appends type, code and value after two native time words.
	const size = int(unsafe.Sizeof(unix.Timeval{})) + 8
	var buf [size]byte
	var frame scannerFrame
	for {
		if _, err := io.ReadFull(file, buf[:]); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		event := buf[size-8:]
		typ := binary.NativeEndian.Uint16(event)
		code := binary.NativeEndian.Uint16(event[2:])
		if typ == 0 && code == 3 {
			return errors.New("USB scanner input overrun")
		}
		if typ == 1 {
			if line := frame.key(code, binary.NativeEndian.Uint32(event[4:])); line != "" {
				if err := emit(line); err != nil {
					return err
				}
			}
		}
	}
}
