package industrialread_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	industrial "backend/internal/industrialread"
	"backend/internal/industrialread/snmp"

	"github.com/gosnmp/gosnmp"

	"github.com/vapourismo/knx-go/knx/cemi"
	"github.com/vapourismo/knx-go/knx/knxnet"
)

func bytesHex(s string) []byte {
	b, e := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if e != nil {
		panic(e)
	}
	return b
}
func readN(c net.Conn, n int) ([]byte, error) {
	b := make([]byte, n)
	_, e := io.ReadFull(c, b)
	return b, e
}
func send(c net.Conn, b []byte) error { _, e := c.Write(b); return e }
func tcpFixture(t *testing.T, handler func(net.Conn) error) string {
	t.Helper()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { l.Close() })
	done := make(chan error, 1)
	go func() {
		c, e := l.Accept()
		if e != nil {
			done <- e
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		done <- handler(c)
	}()
	t.Cleanup(func() {
		select {
		case e := <-done:
			if e != nil {
				t.Error(e)
			}
		case <-time.After(4 * time.Second):
			t.Error("fixture did not finish")
		}
	})
	return l.Addr().String()
}
func fixtureRead(t *testing.T, protocol, address, options string) any {
	t.Helper()
	spec, _ := industrial.Lookup(protocol)
	s, e := industrial.New(protocol, spec.Network+"://"+address, json.RawMessage(options))
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	v, e := s.ReadAt(ctx, address, protocol+":p")
	if e != nil {
		t.Fatal(e)
	}
	return v
}
func TestTCPDriversReadActualFrames(t *testing.T) {
	cases := []struct {
		protocol, options, want string
		serve                   func(net.Conn) error
	}{
		{"s7", `{"rack":0,"slot":1,"points":[{"id":"p","address":"DB1:0","count":2}]}`, `{"hex":"1234"}`, func(c net.Conn) error {
			b, e := readN(c, 22)
			if e != nil {
				return e
			}
			if b[5] != 0xe0 {
				return fmt.Errorf("expected COTP connect")
			}
			b[5] = 0xd0
			if e = send(c, b); e != nil {
				return e
			}
			b, e = readN(c, 25)
			if e != nil {
				return e
			}
			r := bytesHex("0300001b02f080320300000000000800000000f0000001000101e0")
			copy(r[11:13], b[11:13])
			if e = send(c, r); e != nil {
				return e
			}
			b, e = readN(c, 31)
			if e != nil {
				return e
			}
			if b[17] != 4 || b[26] != 1 || b[27] != 0x84 {
				return fmt.Errorf("expected S7 DB1 read %x", b)
			}
			r = bytesHex("0300001b02f0803203000000000002000600000401ff0400101234")
			copy(r[11:13], b[11:13])
			return send(c, r)
		}},
		{"dlt645", `{"meterAddress":"123456789012","points":[{"id":"p","address":"00010000"}]}`, `{"encoding":"dlt645-little-endian","hex":"78563412"}`, func(c net.Conn) error {
			request, err := readN(c, 20)
			if err != nil {
				return err
			}
			if !bytes.Equal(request[:14], bytesHex("fefefefe68129078563412681104")) {
				return fmt.Errorf("unexpected DL/T 645 read request: %x", request)
			}
			reply := bytesHex("6812907856341268910833333433ab896745")
			var checksum byte
			for _, value := range reply {
				checksum += value
			}
			return send(c, append(reply, checksum, 0x16))
		}},
		{"mc-slmp", `{"points":[{"id":"p","address":"D:100:word","count":2}]}`, `[4660,22136]`, func(c net.Conn) error {
			b, e := readN(c, 21)
			if e != nil {
				return e
			}
			if !bytes.Equal(b, bytesHex("500000ffff03000c00100001040000640000a80200")) {
				return fmt.Errorf("MC request %x", b)
			}
			return send(c, bytesHex("d00000ffff03000600000034127856"))
		}},

		{"ethernet-ip", `{"slot":0,"points":[{"id":"p","address":"Temperature"}]}`, `{"cipType":196,"encoding":"little-endian","hex":"2a000000"}`, func(c net.Conn) error {
			b, e := readN(c, 28)
			if e != nil {
				return e
			}
			if b[0] != 0x65 {
				return fmt.Errorf("expected RegisterSession")
			}
			b[4] = 7
			if e = send(c, b); e != nil {
				return e
			}
			h, e := readN(c, 24)
			if e != nil {
				return e
			}
			b, e = readN(c, int(binary.LittleEndian.Uint16(h[2:])))
			if e != nil {
				return e
			}
			if h[0] != 0x6f || !bytes.Contains(b, []byte("Temperature")) || !bytes.Contains(b, []byte{0x4c, 7, 0x91, 11}) {
				return fmt.Errorf("expected routed ReadTag: %x", b)
			}
			payload := bytesHex("000000000000020000000000b2000a00cc000000c4002a000000")
			binary.LittleEndian.PutUint16(h[2:], uint16(len(payload)))
			return send(c, append(h, payload...))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.protocol, func(t *testing.T) {
			address := tcpFixture(t, tc.serve)
			v := fixtureRead(t, tc.protocol, address, tc.options)
			b, e := json.Marshal(v)
			if e != nil || string(b) != tc.want {
				t.Fatalf("got %s, want %s (%v)", b, tc.want, e)
			}
		})
	}
}

func TestFINSReadAndReject(t *testing.T) {
	for _, code := range []uint16{0, 0x1103} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			c, e := net.ListenPacket("udp", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			defer c.Close()
			done := make(chan error, 1)
			go func() {
				b := make([]byte, 64)
				c.SetDeadline(time.Now().Add(2 * time.Second))
				n, a, e := c.ReadFrom(b)
				if e != nil {
					done <- e
					return
				}
				if n != 18 || !bytes.Equal(b[10:18], bytesHex("0101820064000002")) {
					done <- fmt.Errorf("FINS request %x", b[:n])
					return
				}
				r := append([]byte(nil), b[:10]...)
				r[0] = 0xc0
				r[4], r[7] = b[7], b[4]
				r = append(r, 1, 1, byte(code>>8), byte(code))
				if code == 0 {
					r = append(r, 0x12, 0x34, 0x56, 0x78)
				}
				_, e = c.WriteTo(r, a)
				done <- e
			}()
			address := c.LocalAddr().String()
			s, e := industrial.New("fins", "udp://"+address, json.RawMessage(`{"sourceNode":10,"destinationNode":20,"points":[{"id":"p","address":"DM:100","count":2}]}`))
			if e != nil {
				t.Fatal(e)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			v, e := s.ReadAt(ctx, address, "fins:p")
			if code != 0 {
				if e == nil {
					t.Fatal("device rejection accepted")
				}
			} else {
				b, _ := json.Marshal(v)
				if e != nil || string(b) != "[4660,22136]" {
					t.Fatalf("%s %v", b, e)
				}
			}
			if e = <-done; e != nil {
				t.Fatal(e)
			}
		})
	}
}

func TestDeviceOperationTimeoutClosesPendingRead(t *testing.T) {
	address := tcpFixture(t, func(c net.Conn) error {
		if _, err := readN(c, 21); err != nil {
			return err
		}
		// The controller stays silent until the client closes the timed-out request.
		_, err := io.Copy(io.Discard, c)
		return err
	})
	source, err := industrial.New("mc-slmp", "tcp://"+address, json.RawMessage(`{"operationTimeoutMs":40,"points":[{"id":"p","address":"D:100:word","count":2}]}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err = source.ReadAt(ctx, address, "mc-slmp:p"); err == nil || ctx.Err() != nil {
		t.Fatalf("device timeout should expire before parent: %v, parent %v", err, ctx.Err())
	}
}

func TestKNXReadAgainstUDPGateway(t *testing.T) {
	c, e := net.ListenPacket("udp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		for {
			c.SetDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 2048)
			n, addr, e := c.ReadFrom(buf)
			if e != nil {
				done <- e
				return
			}
			var msg knxnet.Service
			if _, e = knxnet.Unpack(buf[:n], &msg); e != nil {
				done <- e
				return
			}
			write := func(s knxnet.ServicePackable) error { _, e := c.WriteTo(knxnet.AllocAndPack(s), addr); return e }
			switch r := msg.(type) {
			case *knxnet.ConnReq:
				e = write(&knxnet.ConnRes{Channel: 1, Control: r.Control})
			case *knxnet.TunnelReq:
				req, ok := r.Payload.(*cemi.LDataReq)
				if !ok {
					done <- fmt.Errorf("expected group read request")
					return
				}
				app, ok := req.Data.(*cemi.AppData)
				if !ok || app.Command != 0 {
					done <- fmt.Errorf("expected group READ only")
					return
				}
				if e = write(&knxnet.TunnelRes{Channel: 1, SeqNumber: r.SeqNumber}); e == nil {
					data := req.LData
					data.Data = &cemi.AppData{Command: 1, Data: []byte{1}}
					e = write(&knxnet.TunnelReq{Channel: 1, SeqNumber: 0, Payload: &cemi.LDataInd{LData: data}})
				}
			case *knxnet.DiscReq:
				done <- nil
				return
			}
			if e != nil {
				done <- e
				return
			}
		}
	}()
	v := fixtureRead(t, "knxnet-ip", c.LocalAddr().String(), `{"points":[{"id":"p","address":"1/2/3"}]}`)
	b, _ := json.Marshal(v)
	if string(b) != `{"hex":"01"}` {
		t.Fatalf("%s", b)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
	}
}

func TestSNMPv3ReadAgainstUDPAgent(t *testing.T) {
	t.Run("noAuthNoPriv", func(t *testing.T) { runSNMPFixture(t, false) })
	t.Run("authPriv", func(t *testing.T) { runSNMPFixture(t, true) })
}

func runSNMPFixture(t *testing.T, authenticated bool) {
	t.Helper()
	const engineID = "\x80\x00\x00\x01\x02"
	credentials := snmp.Credentials{Username: "reader", AuthPassphrase: "fixture-auth", PrivPassphrase: "fixture-private"}
	c, e := net.ListenPacket("udp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		params := &gosnmp.UsmSecurityParameters{
			UserName: credentials.Username, AuthoritativeEngineID: engineID,
			AuthoritativeEngineBoots: 1, AuthoritativeEngineTime: 1,
		}
		flags := gosnmp.NoAuthNoPriv
		if authenticated {
			flags = gosnmp.AuthPriv
			params.AuthenticationProtocol, params.AuthenticationPassphrase = gosnmp.SHA256, credentials.AuthPassphrase
			params.PrivacyProtocol, params.PrivacyPassphrase = gosnmp.AES, credentials.PrivPassphrase
			if err := params.InitSecurityKeys(); err != nil {
				done <- err
				return
			}
		}
		decoder := &gosnmp.GoSNMP{Version: gosnmp.Version3, SecurityModel: gosnmp.UserSecurityModel, MsgFlags: flags, SecurityParameters: params}
		for i := 0; i < 2; i++ {
			c.SetDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 4096)
			n, addr, e := c.ReadFrom(buf)
			if e != nil {
				done <- e
				return
			}
			packet, e := decoder.SnmpDecodePacket(buf[:n])
			if e != nil {
				done <- e
				return
			}
			if i > 0 && packet.MsgFlags&gosnmp.AuthPriv != flags {
				done <- fmt.Errorf("unexpected SNMPv3 security level")
				return
			}
			packet.MsgFlags = gosnmp.NoAuthNoPriv
			packet.SecurityParameters = &gosnmp.UsmSecurityParameters{AuthoritativeEngineID: engineID, AuthoritativeEngineBoots: 1, AuthoritativeEngineTime: 1}
			packet.ContextEngineID = engineID
			if i == 0 {
				packet.PDUType = gosnmp.Report
				packet.Variables = []gosnmp.SnmpPDU{{Name: ".1.3.6.1.6.3.15.1.1.4.0", Type: gosnmp.Counter32, Value: uint32(1)}}
			} else {
				if packet.PDUType != gosnmp.GetRequest || len(packet.Variables) != 1 || packet.Variables[0].Name != ".1.3.6.1.2.1.1.3.0" {
					done <- fmt.Errorf("expected sysUpTime GET")
					return
				}
				packet.MsgFlags = flags
				packet.SecurityParameters = params.Copy()
				if e := packet.SecurityParameters.InitPacket(packet); e != nil {
					done <- e
					return
				}
				packet.PDUType = gosnmp.GetResponse
				packet.Variables[0].Type = gosnmp.TimeTicks
				packet.Variables[0].Value = uint32(1234)
			}
			out, e := packet.MarshalMsg()
			if e != nil {
				done <- e
				return
			}
			if _, e = c.WriteTo(out, addr); e != nil {
				done <- e
				return
			}
		}
		done <- nil
	}()
	securityLevel := "noAuthNoPriv"
	if authenticated {
		securityLevel = snmp.AuthPriv
	}
	options := fmt.Sprintf(`{"securityName":"reader","securityLevel":%q,"points":[{"id":"p","address":"1.3.6.1.2.1.1.3.0"}]}`, securityLevel)
	address := c.LocalAddr().String()
	device, err := industrial.New("snmp", "udp://"+address, json.RawMessage(options))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if authenticated {
		if _, err := device.ReadAt(ctx, address, "snmp:p"); err == nil || !strings.Contains(err.Error(), "missing SNMPv3 credential") {
			t.Fatalf("expected missing credential rejection, got %v", err)
		}
		wrong := credentials
		wrong.Username = "another-user"
		if _, err := device.WithSNMPCredentials(wrong); err == nil {
			t.Fatal("bound a different SNMP username")
		}
		device, err = device.WithSNMPCredentials(credentials)
		if err != nil {
			t.Fatal(err)
		}
	}
	v, err := device.ReadAt(ctx, address, "snmp:p")
	if err != nil {
		select {
		case fixtureErr := <-done:
			t.Fatalf("SNMP read: %v, fixture: %v", err, fixtureErr)
		default:
			t.Fatal(err)
		}
	}
	b, _ := json.Marshal(v)
	if !bytes.Contains(b, []byte("1234")) {
		t.Fatalf("missing uptime: %s", b)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
	}
}
