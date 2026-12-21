package sourceprotocol

import (
	"context"
	"errors"

	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/repo"
	"github.com/google/uuid"
)

func (r *Runtime) HIDDevices(ctx context.Context) ([]sourcestream.HIDDevice, error) {
	return listHIDDevices(ctx)
}

func (r *Runtime) PreviewHID(ctx context.Context, endpoint string, timeoutMs int) (sourcestream.HIDPreview, error) {
	var preview sourcestream.HIDPreview
	if !r.hidPreviewMu.TryLock() {
		return preview, repo.ErrConflict
	}
	defer r.hidPreviewMu.Unlock()
	life, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	ready := false
	observed := sourcestream.WithWatchObserver(life, func(up bool) {
		if up {
			ready = true
		}
	})
	err := watchHID(observed, sourcestream.SourceDefinition{Protocol: sourcestream.USBHID, Endpoint: endpoint}, func(input Input) error {
		data := input.Data.(map[string]any)
		preview = sourcestream.HIDPreview{Received: true, Text: data["text"].(string)}
		return context.Canceled
	})
	if preview.Received || (ready && errors.Is(life.Err(), context.DeadlineExceeded) && ctx.Err() == nil) {
		return preview, nil
	}
	return preview, err
}

func emitHIDText(text string, emit func(Input) error) error {
	now := time.Now().UnixMilli()
	data := map[string]any{"eventId": uuid.NewString(), "text": text, "collectedAt": now}
	return emit(Input{ResourceRef: sourcestream.HIDTextResource, ReceivedAt: now, Data: data})
}
