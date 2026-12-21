//go:build windows || darwin || linux

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	serviceLogMaxBytes = 256 << 20
	serviceLogBackups  = 10
	serviceLogKeepAge  = 14 * 24 * time.Hour
)

// serviceLogWriter owns one service's stdout/stderr file. Child processes write
// through os/exec's pipe, so they never retain a descriptor to a rotated file.
// The active filename stays stable for the runtime Logs API.
type serviceLogWriter struct {
	mu       sync.Mutex
	path     string
	file     *os.File
	size     int64
	maxBytes int64
	backups  int
	keepAge  time.Duration
	closed   bool
	closeErr error
	stop     chan struct{}
	done     chan struct{}
}

func newServiceLogWriter(path string) (*serviceLogWriter, error) {
	return openServiceLogWriter(path, serviceLogMaxBytes, serviceLogBackups, serviceLogKeepAge)
}

func openServiceLogWriter(path string, maxBytes int64, backups int, keepAge time.Duration) (*serviceLogWriter, error) {
	if maxBytes <= 0 || backups <= 0 || keepAge <= 0 {
		return nil, errors.New("service log limits must be positive")
	}
	// An earlier launcher could leave an unbounded active file. Keep its newest
	// bytes before opening it for append; preserve mtime for retention decisions.
	if err := trimServiceLog(path, maxBytes); err != nil {
		return nil, err
	}
	w := &serviceLogWriter{path: path, maxBytes: maxBytes, backups: backups, keepAge: keepAge, stop: make(chan struct{}), done: make(chan struct{})}
	if err := w.open(); err != nil {
		return nil, err
	}
	if err := w.maintain(time.Now()); err != nil {
		if w.file != nil {
			w.file.Close()
		}
		return nil, err
	}
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-w.stop:
				return
			case now := <-ticker.C:
				w.mu.Lock()
				if !w.closed {
					if err := w.maintain(now); err != nil {
						fmt.Fprintln(os.Stderr, "service log retention:", err)
					}
				}
				w.mu.Unlock()
			}
		}
	}()
	return w, nil
}

func (w *serviceLogWriter) open() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	w.file, w.size = f, info.Size()
	return nil
}

func (w *serviceLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.open(); err != nil {
			return 0, err
		}
	}
	written := 0
	for len(p) > 0 {
		if w.size >= w.maxBytes {
			if err := w.rotate(); err != nil {
				return written, err
			}
		}
		part := p
		if int64(len(part)) > w.maxBytes-w.size {
			part = part[:int(w.maxBytes-w.size)]
		}
		n, err := w.file.Write(part)
		w.size += int64(n)
		written += n
		p = p[n:]
		if err != nil {
			return written, err
		}
		if n < len(part) {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func (w *serviceLogWriter) Close() error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.stop)
		if w.file != nil {
			w.closeErr = w.file.Close()
		}
	}
	err := w.closeErr
	w.mu.Unlock()
	<-w.done
	return err
}

func (w *serviceLogWriter) backup(index int) string { return w.path + "." + strconv.Itoa(index) }

func (w *serviceLogWriter) rotate() error {
	if err := os.Remove(w.backup(w.backups)); err != nil && !os.IsNotExist(err) {
		return err
	}
	for i := w.backups - 1; i > 0; i-- {
		if err := os.Rename(w.backup(i), w.backup(i+1)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if err := w.file.Close(); err != nil {
		w.file = nil
		return err
	}
	w.file = nil
	if err := os.Rename(w.path, w.backup(1)); err != nil {
		return errors.Join(err, w.open())
	}
	if err := w.open(); err != nil {
		return err
	}
	return w.maintain(time.Now())
}

// Called on startup and hourly even when a service is silent. Rotation keeps
// file modification times, so restarting or renaming cannot renew old logs.
func (w *serviceLogWriter) maintain(now time.Time) error {
	for i := 1; i <= w.backups; i++ {
		path := w.backup(i)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() && (now.Sub(info.ModTime()) > w.keepAge || info.Size() > w.maxBytes) {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	return nil
}

func trimServiceLog(path string, maxBytes int64) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("service log is not a regular file: %s", path)
	}
	if info.Size() <= maxBytes {
		return nil
	}
	source, err := os.Open(path)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".trim-*")
	if err != nil {
		return err
	}
	defer os.Remove(target.Name())
	defer target.Close()
	if _, err := io.Copy(target, io.NewSectionReader(source, info.Size()-maxBytes, maxBytes)); err != nil {
		return err
	}
	if err := target.Sync(); err != nil {
		return err
	}
	if err := target.Close(); err != nil {
		return err
	}
	if err := source.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(target.Name(), info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	return os.Rename(target.Name(), path)
}
