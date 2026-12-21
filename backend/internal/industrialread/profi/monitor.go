// Package profi decodes input snapshots from dedicated receive-only taps.
// It has no controller, bus master or device command path.
package profi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	"backend/internal/industrialread/wire"
)

const (
	PN = "profinet-io"
	DP = "profibus-dp"
)

var (
	ErrUnavailable = errors.New("passive monitor unavailable")
	ErrQuality     = errors.New("invalid cyclic input")
	localName      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)
)

type Monitor struct {
	protocol, port     string
	timeout            time.Duration
	inputBytes         int
	device, controller net.HardwareAddr
	frameID            uint16
	master, slave      byte
	baud               int
}

func unicast(s string) (net.HardwareAddr, error) {
	mac, err := net.ParseMAC(s)
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() != strings.ToLower(s) || bytes.Equal(mac, make([]byte, 6)) {
		return nil, fmt.Errorf("expected unicast MAC")
	}
	return mac, nil
}

func New(protocol, endpoint string, raw json.RawMessage) (*Monitor, error) {
	name, ok := strings.CutPrefix(endpoint, protocol+"://local/")
	if !ok || !localName.MatchString(name) {
		return nil, fmt.Errorf("invalid monitor endpoint")
	}
	m := &Monitor{protocol: protocol, port: name}
	type common struct {
		InputBytes int `json:"inputBytes"`
		Timeout    int `json:"operationTimeoutMs"`
	}
	var opts common
	switch protocol {
	case PN:
		var cfg struct {
			common
			Device     string `json:"deviceMac"`
			Controller string `json:"controllerMac"`
			FrameID    uint16 `json:"frameIdentifier"`
		}
		if wire.Decode(raw, &cfg) != nil || len(name) > 15 || cfg.FrameID < 0x8000 || cfg.FrameID > 0xf7ff || cfg.InputBytes < 36 || cfg.InputBytes > 1440 {
			return nil, fmt.Errorf("invalid PROFINET connection")
		}
		device, err := unicast(cfg.Device)
		if err != nil {
			return nil, err
		}
		controller, err := unicast(cfg.Controller)
		if err != nil || bytes.Equal(device, controller) {
			return nil, fmt.Errorf("invalid controller MAC")
		}
		m.device, m.controller, m.frameID = device, controller, cfg.FrameID
		opts = cfg.common
	case DP:
		var cfg struct {
			common
			Master *byte `json:"masterAddress"`
			Slave  *byte `json:"slaveAddress"`
			Baud   int   `json:"baudRate"`
		}
		if wire.Decode(raw, &cfg) != nil || cfg.Master == nil || cfg.Slave == nil || *cfg.Master > 125 || *cfg.Slave > 125 || *cfg.Master == *cfg.Slave || cfg.InputBytes < 1 || cfg.InputBytes > 244 {
			return nil, fmt.Errorf("invalid PROFIBUS connection")
		}
		switch cfg.Baud {
		case 9600, 19200, 45450, 93750, 187500, 500000, 1500000, 3000000, 6000000, 12000000:
		default:
			return nil, fmt.Errorf("invalid DP baud rate")
		}
		m.master, m.slave, m.baud = *cfg.Master, *cfg.Slave, cfg.Baud
		opts = cfg.common
	default:
		return nil, fmt.Errorf("unknown monitor protocol")
	}
	if opts.Timeout < 0 || opts.Timeout > 10000 {
		return nil, fmt.Errorf("invalid monitor timeout")
	}
	if opts.Timeout == 0 {
		opts.Timeout = 3000
	}
	m.timeout = time.Duration(opts.Timeout) * time.Millisecond
	m.inputBytes = opts.InputBytes
	return m, nil
}

type field struct {
	wire.InputField
	iops int
}

func parse(protocol string, p wire.ScalarPoint, limit int) (field, error) {
	parts := strings.Split(p.Address, ":")
	if p.Count != 1 || p.DataType != "" {
		return field{}, fmt.Errorf("expected one process value")
	}
	status := -1
	if protocol == PN {
		if len(parts) != 3 {
			return field{}, fmt.Errorf("expected offset:IOPS:type")
		}
		n, err := strconv.Atoi(parts[1])
		if err != nil || n < 1 || n >= limit || strconv.Itoa(n) != parts[1] {
			return field{}, fmt.Errorf("invalid IOPS offset")
		}
		// A submodule's provider status follows its data.
		status, limit = n, n
	} else if protocol != DP || len(parts) != 2 {
		return field{}, fmt.Errorf("expected offset:type")
	}
	f, err := wire.ParseInputField(parts[0], parts[len(parts)-1], limit)
	return field{f, status}, err
}

func ValidatePoint(protocol string, p wire.ScalarPoint) error {
	limit := 244
	if protocol == PN {
		limit = 1440
	}
	_, err := parse(protocol, p, limit)
	return err
}

func (m *Monitor) Validate(points []wire.ScalarPoint) error {
	for _, p := range points {
		if _, err := parse(m.protocol, p, m.inputBytes); err != nil {
			return err
		}
	}
	return nil
}

// Read waits for a fresh matching telegram even for a connection probe.
func (m *Monitor) Read(ctx context.Context, points []wire.ScalarPoint) (map[string]any, error) {
	if err := m.Validate(points); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	data, err := m.receive(ctx)
	if err != nil {
		return nil, err
	}
	return m.decode(data, points)
}

func (m *Monitor) decode(data []byte, points []wire.ScalarPoint) (map[string]any, error) {
	if len(data) != m.inputBytes {
		return nil, ErrQuality
	}
	values := make(map[string]any, len(points))
	for _, p := range points {
		f, err := parse(m.protocol, p, len(data))
		if err != nil {
			return nil, err
		}
		if f.iops >= 0 && data[f.iops] != 0x80 {
			return nil, ErrQuality
		}
		v, err := f.Decode(data)
		if err != nil {
			return nil, err
		}
		values[m.protocol+":"+p.ID] = v
	}
	return values, nil
}

// Ethernet frames exclude the FCS. The APDU status follows cyclic data and padding.
func (m *Monitor) profinet(frame []byte) ([]byte, error) {
	if len(frame) < 20 || !bytes.Equal(frame[:6], m.controller) || !bytes.Equal(frame[6:12], m.device) {
		return nil, nil
	}
	payload := frame[12:]
	if binary.BigEndian.Uint16(payload) == 0x8100 {
		payload = payload[4:]
	}
	if binary.BigEndian.Uint16(payload) != 0x8892 || binary.BigEndian.Uint16(payload[2:]) != m.frameID {
		return nil, nil
	}
	// Only normal primary, valid, running frames without a provider problem.
	if len(payload) != m.inputBytes+8 || payload[len(payload)-2] != 0x35 || payload[len(payload)-1] != 0 {
		return nil, ErrQuality
	}
	return payload[4 : len(payload)-4], nil
}
