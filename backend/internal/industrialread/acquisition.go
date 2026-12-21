package industrialread

import (
	"context"
	"fmt"
	"net"
	"regexp"

	"backend/internal/industrialread/ads"
	"backend/internal/industrialread/ethercat"
	"backend/internal/industrialread/iolink"
	"backend/internal/industrialread/iv2"
	"backend/internal/industrialread/profi"
	"backend/internal/industrialread/wire"
)

// Acquisition is populated only by a published Stream, never by Source options.
type Acquisition struct {
	Method         string             `json:"method,omitempty"`
	PollIntervalMs int                `json:"pollIntervalMs"`
	Points         []wire.ScalarPoint `json:"points"`
}

var adsPointID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

func (a Acquisition) Validate(protocol string) error {
	if a.Method != "" && (protocol != "ads" || (a.Method != "poll" && a.Method != "subscribe")) {
		return fmt.Errorf("invalid industrial acquisition method or cycle")
	}
	ids, limit := idPattern, 128
	switch protocol {
	case "ads":
		if a.Method == "subscribe" && a.PollIntervalMs > ads.MaxCycleMs {
			return fmt.Errorf("invalid ADS subscription cycle")
		}
		ids, limit = adsPointID, ads.MaxPoints
	case "ethercat", "io-link", "keyence-iv2", profi.PN, profi.DP:
	default:
		return fmt.Errorf("unsupported acquisition protocol")
	}
	if len(a.Points) < 1 || len(a.Points) > limit || a.PollIntervalMs < 100 || a.PollIntervalMs > 3600000 {
		return fmt.Errorf("invalid industrial acquisition")
	}
	seen := make(map[string]bool, len(a.Points))
	for _, p := range a.Points {
		if !ids.MatchString(p.ID) || seen[p.ID] || len(p.Address) > 256 {
			return fmt.Errorf("invalid or duplicate point")
		}
		seen[p.ID] = true
		switch protocol {
		case profi.PN, profi.DP:
			if err := profi.ValidatePoint(protocol, p); err != nil {
				return err
			}
		case "io-link":
			if err := iolink.Validate(p); err != nil {
				return err
			}
		case "keyence-iv2":
			if err := iv2.Validate(p); err != nil {
				return err
			}
		case "ads":
			if err := ads.ValidatePoint(p); err != nil {
				return err
			}
		case "ethercat":
			if p.DataType != "" {
				return fmt.Errorf("EtherCAT type belongs to the SDO address")
			}
			if err := ethercat.ValidatePoint(sdoPoint(p)); err != nil {
				return err
			}
		}
	}
	return nil
}

func sdoPoint(p wire.ScalarPoint) wire.Point {
	return wire.Point{ID: p.ID, Address: p.Address, Count: p.Count}
}

// WithSDOs binds validated objects to a private copy for one watch.
func (s Source) WithSDOs(a Acquisition) (Source, error) {
	if s.spec.Protocol != "ethercat" {
		return Source{}, fmt.Errorf("SDO requires EtherCAT")
	}
	if err := a.Validate(s.spec.Protocol); err != nil {
		return Source{}, err
	}
	s.points = make([]wire.Point, len(a.Points))
	for i, p := range a.Points {
		s.points[i] = sdoPoint(p)
	}
	return s, nil
}

// ValidateMonitorLayout checks Stream offsets against the actual frame length.
func (s Source) ValidateMonitorLayout(a Acquisition) error {
	if s.monitor == nil {
		return fmt.Errorf("passive monitor required")
	}
	return s.monitor.Validate(a.Points)
}

// SensorSnapshot probes identity or observes a matching frame when a is nil.
// Network clients may connect only to a host-pinned numeric endpoint.
func (s Source) SensorSnapshot(ctx context.Context, addr string, a *Acquisition) (map[string]any, error) {
	var points []wire.ScalarPoint
	if a != nil {
		if err := a.Validate(s.spec.Protocol); err != nil {
			return nil, err
		}
		points = a.Points
	}
	if s.monitor != nil {
		return s.monitor.Read(ctx, points)
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil || net.ParseIP(host) == nil {
		return nil, fmt.Errorf("expected pinned sensor address")
	}
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	switch s.spec.Protocol {
	case "io-link":
		return iolink.Read(ctx, s.endpoint, addr, points)
	case "keyence-iv2":
		return iv2.Read(ctx, addr, points)
	}
	return nil, fmt.Errorf("unsupported sensor protocol")
}
