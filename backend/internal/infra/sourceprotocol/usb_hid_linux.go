package sourceprotocol

import (
	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol/evdev"
	"context"
	"fmt"
)

func listHIDDevices(ctx context.Context) ([]sourcestream.HIDDevice, error) {
	devices, err := evdev.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", sourcestream.ErrUnavailable, err)
	}
	out := make([]sourcestream.HIDDevice, 0, len(devices))
	for _, d := range devices {
		out = append(out, sourcestream.HIDDevice{Endpoint: d.Key, Label: d.Label})
	}
	return out, nil
}

func watchHID(ctx context.Context, def sourcestream.SourceDefinition, emit func(Input) error) error {
	devices, err := evdev.List(ctx)
	if err != nil {
		return fmt.Errorf("%w: %v", sourcestream.ErrUnavailable, err)
	}
	for _, d := range devices {
		if d.Key != def.Endpoint {
			continue
		}
		f, err := d.Open()
		if err != nil {
			return fmt.Errorf("%w: %v", sourcestream.ErrUnavailable, err)
		}
		defer f.Close()
		if emit == nil {
			return nil
		}
		sourcestream.ReportWatchReady(ctx, true)
		defer sourcestream.ReportWatchReady(ctx, false)
		return evdev.Read(ctx, f, func(text string) error { return emitHIDText(text, emit) })
	}
	return sourcestream.ErrUnavailable
}
