// Package industrial keeps protocol registration separate from individual drivers.
package industrialread

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"backend/internal/industrialread/ads"
	"backend/internal/industrialread/cip"
	"backend/internal/industrialread/cnc"
	"backend/internal/industrialread/dlt645"
	"backend/internal/industrialread/ethercat"
	"backend/internal/industrialread/fins"
	"backend/internal/industrialread/iec104"
	"backend/internal/industrialread/instrument"
	"backend/internal/industrialread/knx"
	"backend/internal/industrialread/mc"
	"backend/internal/industrialread/profi"
	"backend/internal/industrialread/rtu"
	"backend/internal/industrialread/s7"
	"backend/internal/industrialread/snmp"
	"backend/internal/industrialread/wire"
)

//go:embed protocols.json
var catalogJSON []byte

type Spec struct {
	Protocol       string          `json:"protocol"`
	Name           string          `json:"name"`
	Network        string          `json:"network"`
	DefaultPort    int             `json:"defaultPort"`
	Description    string          `json:"description"`
	Schema         map[string]any  `json:"schema"`
	ExampleOptions json.RawMessage `json:"exampleOptions"`
}

func Specs() []Spec {
	var specs []Spec
	if err := json.Unmarshal(catalogJSON, &specs); err != nil {
		panic(err)
	}
	return specs
}

// Driver construction is a hot path. Keep the wire lookup independent of the
// mutable JSON schemas returned to catalog callers.
var networkByProtocol = func() map[string]string {
	out := map[string]string{}
	for _, s := range Specs() {
		out[s.Protocol] = s.Network
	}
	return out
}()

func Supports(protocol string) bool { _, ok := networkByProtocol[protocol]; return ok }

func Lookup(protocol string) (Spec, bool) {
	for _, s := range Specs() {
		if s.Protocol == protocol {
			return s, true
		}
	}
	return Spec{}, false
}
func Protocols() []string {
	var result []string
	for _, s := range Specs() {
		result = append(result, s.Protocol)
	}
	return result
}

var factories = map[string]func(json.RawMessage) (wire.Driver, error){
	"dlt645":          dlt645.New,
	"ethercat":        ethercat.New,
	"ethernet-ip":     cip.New,
	"fanuc-focas":     cnc.NewFanuc,
	"fins":            fins.New,
	"heidenhain-lsv2": cnc.NewHeidenhain,
	"iec104":          iec104.New,
	"knxnet-ip":       knx.New,
	"mc-slmp":         mc.New,
	"modbus-rtu":      rtu.New,
	"mt-sics":         instrument.NewScale,
	"s7":              s7.New,
	"serial-line":     instrument.NewLine,
	"snmp":            snmp.New,
}

type Source struct {
	timeout   time.Duration
	spec      Spec
	endpoint  string
	points    []wire.Point
	driver    wire.Driver
	adsDriver *ads.Driver
	monitor   *profi.Monitor
	serial    serialMode
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

func New(protocol, endpoint string, options json.RawMessage) (Source, error) {
	network, ok := networkByProtocol[protocol]
	if !ok {
		return Source{}, fmt.Errorf("unsupported industrial protocol")
	}
	if protocol == profi.PN || protocol == profi.DP {
		monitor, err := profi.New(protocol, endpoint, options)
		if err != nil {
			return Source{}, err
		}
		return Source{spec: Spec{Protocol: protocol, Network: network}, endpoint: endpoint, monitor: monitor}, nil
	}
	u, e := url.Parse(endpoint)
	if e != nil {
		return Source{}, e
	}
	local := (protocol == "serial-line" || protocol == "mt-sics" || protocol == "modbus-rtu") && u.Scheme == "serial"
	if protocol == "ethercat" {
		if _, e = ethercat.Master(endpoint); e != nil {
			return Source{}, e
		}
	} else if local {
		if _, e = serialDevice(u); e != nil {
			return Source{}, e
		}
	} else {
		if protocol == "io-link" && u.Scheme == "https" {
			network = "https"
		}
		if u.Scheme != network || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != "" || u.RawPath != "" {
			return Source{}, fmt.Errorf("expected %s://host:port", network)
		}
		host, port, e := net.SplitHostPort(u.Host)
		n, e2 := strconv.Atoi(port)
		if e != nil || e2 != nil || host == "" || strings.ContainsAny(host, "%\\ /\t\r\n") || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return Source{}, fmt.Errorf("invalid industrial endpoint")
		}
	}
	if protocol == "io-link" || protocol == "keyence-iv2" {
		var cfg *struct {
			OperationTimeoutMs int `json:"operationTimeoutMs"`
		}
		if wire.Decode(options, &cfg) != nil || cfg == nil || strings.Contains(endpoint, "#") || cfg.OperationTimeoutMs < 0 || cfg.OperationTimeoutMs > 10000 {
			return Source{}, fmt.Errorf("invalid sensor connection options")
		}
		timeout := time.Duration(cfg.OperationTimeoutMs) * time.Millisecond
		if timeout == 0 {
			timeout = 10 * time.Second
		}
		return Source{spec: Spec{Protocol: protocol, Network: network}, endpoint: endpoint, timeout: timeout}, nil
	}
	if protocol == "ads" {
		driver, err := ads.New(options)
		if err != nil {
			return Source{}, err
		}
		return Source{spec: Spec{Protocol: protocol, Network: network}, endpoint: endpoint, adsDriver: driver, points: driver.WriteResources()}, nil
	}
	factory := factories[protocol]
	if factory == nil {
		return Source{}, fmt.Errorf("industrial driver unavailable")
	}
	driver, e := factory(options)
	if e != nil {
		return Source{}, e
	}
	var port serialMode
	if e = json.Unmarshal(options, &port); e != nil {
		return Source{}, e
	}
	if e = port.validate(); e != nil {
		return Source{}, e
	}
	if !local && port != (serialMode{}) {
		return Source{}, fmt.Errorf("serial settings require a local port")
	}
	var common wire.Options
	if e = json.Unmarshal(options, &common); e != nil {
		return Source{}, e
	}
	if protocol != "ethercat" && (len(common.Points) < 1 || len(common.Points) > 128) {
		return Source{}, fmt.Errorf("configure 1..128 read points")
	}
	seen := map[string]bool{}
	for i := range common.Points {
		p := &common.Points[i]
		if !idPattern.MatchString(p.ID) || seen[p.ID] || len(p.Address) > 256 {
			return Source{}, fmt.Errorf("invalid or duplicate point ID/address")
		}
		seen[p.ID] = true
		if p.Count == 0 {
			p.Count = 1
		}
		if p.Writable {
			writer, ok := driver.(wire.Writer)
			if !ok {
				return Source{}, fmt.Errorf("point %s has no write operation", p.ID)
			}
			if err := writer.ValidateWrite(*p); err != nil {
				return Source{}, fmt.Errorf("point %s: %w", p.ID, err)
			}
		} else if p.WriteType != "" {
			return Source{}, fmt.Errorf("write type requires a writable point")
		}
		if e = driver.Validate(*p); e != nil {
			return Source{}, fmt.Errorf("point %s: %w", p.ID, e)
		}
	}
	if common.OperationTimeoutMs < 0 || common.OperationTimeoutMs > 10000 {
		return Source{}, fmt.Errorf("invalid industrial operation timeout")
	}
	timeout := 10 * time.Second
	if common.OperationTimeoutMs > 0 {
		timeout = time.Duration(common.OperationTimeoutMs) * time.Millisecond
	}
	return Source{spec: Spec{Protocol: protocol, Network: network}, endpoint: endpoint, points: common.Points, driver: driver, serial: port, timeout: timeout}, nil
}
func (s Source) ADSDriver() *ads.Driver { return s.adsDriver }
func (s Source) RequiresSNMPCredentials() bool {
	driver, ok := s.driver.(snmp.Driver)
	return ok && driver.RequiresCredentials()
}

func (s Source) WithSNMPCredentials(credentials snmp.Credentials) (Source, error) {
	driver, ok := s.driver.(snmp.Driver)
	if !ok {
		return Source{}, fmt.Errorf("SNMP credentials require an SNMP Source")
	}
	bound, err := driver.WithCredentials(credentials)
	if err != nil {
		return Source{}, err
	}
	s.driver = bound
	return s, nil
}

func (s Source) Points() []wire.Point { return append([]wire.Point(nil), s.points...) }
func (s Source) HasResource(ref string) bool {
	for _, p := range s.points {
		if ref == s.spec.Protocol+":"+p.ID {
			return true
		}
	}
	return false
}

func (s Source) CanWrite(ref string) bool {
	for _, p := range s.points {
		if ref == s.spec.Protocol+":"+p.ID {
			return p.Writable
		}
	}
	return false
}
func (s Source) WriteAt(ctx context.Context, address, ref string, value json.RawMessage) (any, error) {
	if !s.CanWrite(ref) || len(value) == 0 || len(value) > 65536 {
		return nil, fmt.Errorf("point write unavailable")
	}
	return s.pointAt(ctx, address, ref, value)
}
func (s Source) ReadLocal(ctx context.Context, ref string) (any, error) {
	if s.spec.Protocol == "ethercat" {
		return s.transfer(ctx, s.endpoint, ref, nil)
	}
	return s.local(ctx, ref, nil)
}

// ReadAt requires a pinned numerical address supplied by the trusted host.
func (s Source) ReadAt(ctx context.Context, address, ref string) (any, error) {
	return s.pointAt(ctx, address, ref, nil)
}
func (s Source) pointAt(ctx context.Context, address, ref string, input json.RawMessage) (any, error) {
	host, _, err := net.SplitHostPort(address)
	if s.spec.Protocol == "ethercat" || err != nil || net.ParseIP(host) == nil {
		return nil, fmt.Errorf("host must supply a pinned numerical address")
	}
	return s.transfer(ctx, address, ref, input)
}

func (s Source) transfer(ctx context.Context, address, ref string, input json.RawMessage) (any, error) {
	if s.adsDriver != nil {
		return nil, fmt.Errorf("ADS requires a shared session")
	}
	for _, p := range s.points {
		if ref == s.spec.Protocol+":"+p.ID {
			bounded, cancel := context.WithTimeout(ctx, s.timeout)
			defer cancel()
			if input != nil {
				writer, ok := s.driver.(wire.Writer)
				if !ok || !p.Writable {
					return nil, fmt.Errorf("point write unavailable")
				}
				return writer.Write(bounded, address, p, input)
			}
			value, err := s.driver.Read(bounded, address, p)
			if err == nil {
				err = bounded.Err()
			}
			return value, err
		}
	}
	return nil, fmt.Errorf("point is not declared by this Source")
}
