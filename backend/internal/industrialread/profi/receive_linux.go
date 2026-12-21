package profi

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The operator provisions the mirror port. Never request promiscuous mode or
// change interface flags. Bind to this NIC and PN-RT only before receiving.
func (m *Monitor) openPN() (int, error) {
	if !slices.Contains(strings.Split(os.Getenv("TIER0_SOURCE_PROFINET_INTERFACES"), ","), m.port) {
		return -1, ErrUnavailable
	}
	iface, err := net.InterfaceByName(m.port)
	if err != nil {
		return -1, err
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return -1, err
	}
	addr := &unix.SockaddrLinklayer{Protocol: binary.NativeEndian.Uint16([]byte{0x88, 0x92}), Ifindex: iface.Index}
	if err = unix.Bind(fd, addr); err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// Only explicitly mapped, receive-only monitor adapters are allowed. Keep
// these separate from serial ports that can be used for active protocols.
func (m *Monitor) openDP() (int, error) {
	dir := os.Getenv("TIER0_SOURCE_PROFIBUS_DIR")
	if !filepath.IsAbs(dir) {
		return -1, ErrUnavailable
	}
	fd, err := unix.Open(filepath.Join(dir, m.port), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR || unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		unix.Close(fd)
		return -1, ErrUnavailable
	}
	// Raw 8E1. BOTHER supports the non-standard DP rates. No flow control,
	// echo or output processing. Discard bytes queued before this sample.
	speed := uint32(m.baud)
	cfg := &unix.Termios{Iflag: unix.INPCK | unix.IGNPAR | unix.IGNBRK, Cflag: unix.CLOCAL | unix.CREAD | unix.CS8 | unix.PARENB | unix.BOTHER, Ispeed: speed, Ospeed: speed}
	cfg.Cc[unix.VMIN] = 1
	if err = unix.IoctlSetTermios(fd, unix.TCSETS2, cfg); err == nil {
		var active *unix.Termios
		active, err = unix.IoctlGetTermios(fd, unix.TCGETS2)
		if err == nil && active.Ispeed != speed {
			err = ErrUnavailable
		}
	}
	if err == nil {
		err = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func (m *Monitor) receive(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var fd int
	var err error
	if m.protocol == PN {
		fd, err = m.openPN()
	} else {
		fd, err = m.openDP()
	}
	if err != nil {
		return nil, errors.Join(ErrUnavailable, err)
	}
	defer unix.Close(fd)
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var buf [2048]byte
	used := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ms := 50
		if deadline, ok := ctx.Deadline(); ok {
			ms = min(ms, max(1, int(time.Until(deadline)/time.Millisecond)))
		}
		n, err := unix.Poll(fds, ms)
		if err == unix.EINTR || err == nil && n == 0 {
			continue
		}
		if err != nil || fds[0].Revents&unix.POLLIN == 0 {
			return nil, ErrUnavailable
		}
		n, err = unix.Read(fd, buf[used:])
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		}
		if err != nil || n == 0 {
			return nil, ErrUnavailable
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if m.protocol == PN {
			data, err := m.profinet(buf[:n])
			if err != nil || data != nil {
				return data, err
			}
			continue
		}
		data, rest, err := m.dpInput(buf[:used+n])
		if err != nil || data != nil {
			return data, err
		}
		used = copy(buf[:], rest)
	}
}
