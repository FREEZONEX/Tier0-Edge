package profi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Run only inside a disposable networkless Linux container. Never use a host NIC.
func TestIsolatedMonitorIO(t *testing.T) {
	if os.Getenv("TIER0_TEST_ISOLATED_PROFI") != "1" {
		t.Skip("requires an isolated Linux test container")
	}
	t.Run("DP", func(t *testing.T) {
		fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
			t.Fatal(err)
		}
		n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err = os.Symlink(fmt.Sprintf("/dev/pts/%d", n), filepath.Join(dir, "lo")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TIER0_SOURCE_PROFIBUS_DIR", dir)
		m := monitor(t, DP)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			for ctx.Err() == nil {
				time.Sleep(15 * time.Millisecond)
				unix.Write(fd, dpFrame[:6])
				time.Sleep(time.Millisecond)
				unix.Write(fd, dpFrame[6:])
			}
		}()
		v, err := m.Read(ctx, points("0:uint16"))
		cancel()
		<-done
		if err != nil || v[DP+":a"] != uint16(42) {
			t.Fatal(v, err)
		}
		// Idle reads must time out without returning the previous input.
		m.timeout = 50 * time.Millisecond
		if v, err = m.Read(t.Context(), points("0:uint16")); !errors.Is(err, context.DeadlineExceeded) || v != nil {
			t.Fatal(v, err)
		}
	})
	t.Run("PN", func(t *testing.T) {
		t.Setenv("TIER0_SOURCE_PROFINET_INTERFACES", "lo")
		m := monitor(t, PN)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		fd, err := m.openPN()
		if err != nil {
			t.Fatal(err)
		}
		defer unix.Close(fd)
		done := make(chan error, 1)
		go func() {
			for ctx.Err() == nil {
				time.Sleep(15 * time.Millisecond)
				if _, err := unix.Write(fd, pnFrame()); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}()
		v, err := m.Read(ctx, points("0:2:int16", "3:7:float32"))
		cancel()
		if e := <-done; e != nil {
			t.Fatal(e)
		}
		if err != nil || v[PN+":a"] != int16(-2) || v[PN+":b"] != float32(10) {
			t.Fatal(v, err)
		}
	})
}
