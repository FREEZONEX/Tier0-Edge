// Package loglimit aggregates noisy runtime errors at explicitly selected sources.
// It must not be used for audit records, fatal errors, or business event storage.
package loglimit

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
)

const (
	window          = time.Minute
	maxSamples      = 8
	maxMessageBytes = 16 * 1024
)

var registry struct {
	sync.Mutex
	loggers []*Logger
}

// Logger is a process-wide bucket for one fixed operation, not one per request,
// topic or object. Both retained messages and output per window are bounded.
type Logger struct {
	mu         sync.Mutex
	source     string
	seen       map[string]struct{}
	suppressed uint64
	latest     string
	started    time.Time
	timer      *time.Timer
	generation uint64
}

// New should be called once per operation at package initialization.
func New(source string) *Logger {
	l := &Logger{source: source}
	registry.Lock()
	registry.loggers = append(registry.loggers, l)
	registry.Unlock()
	return l
}

// Errorf preserves the first occurrence of up to eight distinct samples in each
// minute. Repeats and further variants (e.g. changing topic IDs) are counted.
func (l *Logger) Errorf(ctx context.Context, format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	if len(message) > maxMessageBytes {
		message = message[:maxMessageBytes] + " [truncated]"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.timer == nil {
		l.seen = make(map[string]struct{}, maxSamples)
		l.started = time.Now()
		generation := l.generation
		l.timer = time.AfterFunc(window, func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if l.generation == generation {
				l.flushLocked()
			}
		})
	}
	_, repeated := l.seen[message]
	if repeated || len(l.seen) >= maxSamples {
		l.suppressed++
		l.latest = message
		return
	}
	l.seen[message] = struct{}{}
	logx.WithContext(ctx).Errorw(message, logx.Field("error_source", l.source))
}

func (l *Logger) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flushLocked()
}

func (l *Logger) flushLocked() {
	l.generation++
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if l.suppressed > 0 {
		logx.Errorw("runtime errors aggregated",
			logx.Field("error_source", l.source),
			logx.Field("suppressed_count", l.suppressed),
			logx.Field("window_seconds", time.Since(l.started).Seconds()),
			logx.Field("latest_error", l.latest))
	}
	l.seen = nil
	l.suppressed = 0
	l.latest = ""
}

// FlushAll emits pending summaries before the application closes its log writer.
func FlushAll() {
	registry.Lock()
	loggers := append([]*Logger(nil), registry.loggers...)
	registry.Unlock()
	for _, l := range loggers {
		l.flush()
	}
}
