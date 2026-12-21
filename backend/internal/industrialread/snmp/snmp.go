// Package snmp implements bounded SNMPv3 point reads and configured writes.
package snmp

import (
	"backend/internal/industrialread/wire"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/gosnmp/gosnmp"
	"net"
	"strconv"
	"strings"
)

type Options struct {
	wire.Options
	SecurityName  string `json:"securityName"`
	SecurityLevel string `json:"securityLevel,omitempty"`
}

const AuthPriv = "authPriv"

type Credentials struct {
	Username       string `json:"username"`
	AuthPassphrase string `json:"authPassphrase"`
	PrivPassphrase string `json:"privPassphrase"`
}

func (c Credentials) Valid() bool {
	return validSecurityName(c.Username) && validPassphrase(c.AuthPassphrase) && validPassphrase(c.PrivPassphrase)
}

func validSecurityName(name string) bool {
	return name != "" && len(name) <= 32 && !strings.ContainsAny(name, "\x00\r\n")
}

func validPassphrase(value string) bool {
	return len(value) >= 8 && len(value) <= 255 && !strings.ContainsAny(value, "\x00\r\n")
}

type Driver struct {
	options     Options
	credentials Credentials
}

func (d Driver) RequiresCredentials() bool { return d.options.SecurityLevel == AuthPriv }

func (d Driver) WithCredentials(c Credentials) (Driver, error) {
	if !d.RequiresCredentials() || !c.Valid() || c.Username != d.options.SecurityName {
		return Driver{}, fmt.Errorf("invalid SNMPv3 credential binding")
	}
	d.credentials = c
	return d, nil
}

func New(raw json.RawMessage) (wire.Driver, error) {
	var o Options
	if e := wire.Decode(raw, &o); e != nil {
		return nil, e
	}
	if !validSecurityName(o.SecurityName) {
		return nil, fmt.Errorf("SNMPv3 securityName is required (max 32 bytes)")
	}
	if o.SecurityLevel != "" && o.SecurityLevel != "noAuthNoPriv" && o.SecurityLevel != AuthPriv {
		return nil, fmt.Errorf("unsupported SNMPv3 security level")
	}
	return Driver{options: o}, nil
}
func (Driver) Validate(p wire.Point) error {
	f := strings.Split(strings.TrimPrefix(p.Address, "."), ".")
	if len(f) < 2 || len(f) > 128 || p.Count != 1 {
		return fmt.Errorf("SNMP requires a numeric OID, count 1")
	}
	for _, s := range f {
		if _, e := strconv.ParseUint(s, 10, 32); e != nil {
			return fmt.Errorf("invalid SNMP OID")
		}
	}
	a, _ := strconv.Atoi(f[0])
	b, _ := strconv.Atoi(f[1])
	if a > 2 || a < 0 || a < 2 && b > 39 {
		return fmt.Errorf("invalid SNMP OID root")
	}
	return nil
}
func (d Driver) ValidateWrite(p wire.Point) error {
	if p.WriteType != "integer" && p.WriteType != "octet-string" && p.WriteType != "gauge" {
		return fmt.Errorf("configure SNMP SET syntax")
	}
	return d.Validate(p)
}
func (d Driver) Write(ctx context.Context, address string, p wire.Point, raw json.RawMessage) (any, error) {
	variable, e := SetValue(p.Address, p.WriteType, raw)
	if e != nil {
		return nil, e
	}
	return d.transfer(ctx, address, p, &variable)
}
func SetValue(oid, syntax string, raw json.RawMessage) (gosnmp.SnmpPDU, error) {
	v := gosnmp.SnmpPDU{Name: oid}
	if string(raw) == "null" {
		return v, fmt.Errorf("SNMP value required")
	}
	switch syntax {
	case "integer":
		var n int32
		if json.Unmarshal(raw, &n) != nil {
			return v, fmt.Errorf("expected Integer32")
		}
		v.Type, v.Value = gosnmp.Integer, int(n)
	case "gauge":
		var n uint32
		if json.Unmarshal(raw, &n) != nil {
			return v, fmt.Errorf("expected Gauge32")
		}
		v.Type, v.Value = gosnmp.Gauge32, uint(n)
	case "octet-string":
		var s string
		if json.Unmarshal(raw, &s) != nil || len(s) > 1024 {
			return v, fmt.Errorf("expected bounded octet string")
		}
		v.Type, v.Value = gosnmp.OctetString, []byte(s)
	default:
		return v, fmt.Errorf("unsupported SNMP write syntax")
	}
	return v, nil
}
func (d Driver) Read(ctx context.Context, address string, p wire.Point) (any, error) {
	return d.transfer(ctx, address, p, nil)
}
func (d Driver) transfer(ctx context.Context, address string, p wire.Point, variable *gosnmp.SnmpPDU) (any, error) {
	if e := d.Validate(p); e != nil {
		return nil, e
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(port)
	timeout, err := wire.Timeout(ctx)
	if err != nil {
		return nil, err
	}
	params := &gosnmp.UsmSecurityParameters{UserName: d.options.SecurityName}
	flags := gosnmp.NoAuthNoPriv
	if d.RequiresCredentials() {
		if !d.credentials.Valid() {
			return nil, fmt.Errorf("missing SNMPv3 credential")
		}
		flags = gosnmp.AuthPriv
		params.AuthenticationProtocol, params.AuthenticationPassphrase = gosnmp.SHA256, d.credentials.AuthPassphrase
		params.PrivacyProtocol, params.PrivacyPassphrase = gosnmp.AES, d.credentials.PrivPassphrase
	}
	c := &gosnmp.GoSNMP{Target: host, Port: uint16(n), Transport: "udp", Version: gosnmp.Version3, SecurityModel: gosnmp.UserSecurityModel, MsgFlags: flags, SecurityParameters: params, Context: ctx, Timeout: timeout, Retries: 0, MaxOids: 1}
	if err = c.Connect(); err != nil {
		return nil, err
	}
	defer c.Conn.Close()
	stop := context.AfterFunc(ctx, func() { c.Conn.Close() })
	defer stop()
	var response *gosnmp.SnmpPacket
	if variable != nil {
		response, err = c.Set([]gosnmp.SnmpPDU{*variable})
		if err != nil {
			return nil, wire.Unconfirmed(err)
		}
	} else {
		response, err = c.Get([]string{p.Address})
	}
	if err != nil {
		return nil, err
	}
	if d.RequiresCredentials() && response != nil {
		params, ok := response.SecurityParameters.(*gosnmp.UsmSecurityParameters)
		if response.MsgFlags&gosnmp.AuthPriv != gosnmp.AuthPriv || !ok || params.UserName != d.options.SecurityName {
			err := fmt.Errorf("invalid authenticated SNMPv3 response")
			if variable != nil {
				return nil, wire.Unconfirmed(err)
			}
			return nil, err
		}
	}
	if response != nil && response.Error != gosnmp.NoError {
		return nil, fmt.Errorf("SNMP request failed: %s", response.Error)
	}
	if response == nil || len(response.Variables) != 1 || strings.TrimPrefix(response.Variables[0].Name, ".") != strings.TrimPrefix(p.Address, ".") {
		err := fmt.Errorf("SNMP response does not match the requested OID")
		if variable != nil {
			return nil, wire.Unconfirmed(err)
		}
		return nil, err
	}
	v := response.Variables[0]
	if v.Type == gosnmp.NoSuchObject || v.Type == gosnmp.NoSuchInstance || v.Type == gosnmp.EndOfMibView {
		return nil, fmt.Errorf("SNMP OID is unavailable")
	}
	value := v.Value
	if b, ok := value.([]byte); ok {
		value = map[string]string{"hex": hex.EncodeToString(b)}
	}
	return map[string]any{"oid": v.Name, "type": v.Type.String(), "value": value}, nil
}
