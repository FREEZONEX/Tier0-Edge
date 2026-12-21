package sourcestream_test

import (
	domain "backend/internal/domain/sourcestream"
	"backend/internal/industrialread"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourceprotocol/opcuaruntime"
	"backend/internal/infra/sourceruntime"
	"backend/internal/infra/streamexecutor"
	"backend/internal/kafkaread"
	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/gosnmp/gosnmp"
	"github.com/otfabric/go-iec104/asdu"
	"github.com/otfabric/go-iec104/server"
	"github.com/stretchr/testify/require"
)

func frameHex(s string) []byte {
	b, e := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if e != nil {
		panic(e)
	}
	return b
}
func frameRead(c net.Conn, n int) ([]byte, error) {
	b := make([]byte, n)
	_, e := io.ReadFull(c, b)
	return b, e
}
func frameSend(c net.Conn, b []byte) error { _, e := c.Write(b); return e }
func frameServer(t *testing.T, handler func(net.Conn) error) string {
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

type nativeStreamLab struct {
	store   *repo.Store
	runtime *sourceprotocol.Runtime
	service *domain.Service
	next    atomic.Int64
	execute func(context.Context, streamexec.ProgramRequest, streamexec.ProgramHost) (streamexec.ProgramResult, error)
}

func newStreamLab(t *testing.T) *nativeStreamLab {
	t.Helper()
	store, _ := testkit.NewTestDB(t)
	rt := sourceprotocol.New()
	t.Cleanup(rt.Close)
	socket := os.Getenv("TIER0_TEST_SOURCE_SOCKET")
	if socket == "" {
		socket = localSourceSocket(t)
	}
	for _, p := range append(domain.IndustrialReadProtocols(), domain.S7, domain.KNXnet) {
		rt.Register(p, sourceprotocol.NewRemoteFieldbus(socket, p))
	}
	rt.Register(domain.OPCUA, sourceprotocol.NewOPCUA(socket))
	rt.Register(domain.Kafka, sourceprotocol.KafkaDriver{})
	s := domain.New(rt, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Cleanup(s.Close)
	lab := &nativeStreamLab{store: store, runtime: rt, service: s}
	lab.execute = streamexec.ExecuteProgram
	if endpoint := os.Getenv("TIER0_TEST_EXECUTOR_HTTPS"); endpoint != "" {
		client, err := streamexecutor.NewHTTPS(endpoint, os.Getenv("TIER0_TEST_EXECUTOR_CA"), os.Getenv("STREAM_EXECUTOR_LOCAL_TOKEN"))
		require.NoError(t, err)
		lab.execute = client.ExecuteProgram
	}
	lab.next.Store(11000)
	return lab
}
func localSourceSocket(t *testing.T) string {
	t.Helper()
	var mounted []sourceruntime.Protocol
	for _, h := range append(sourceprotocol.IndustrialReadHandlers(), sourceprotocol.NewSNMPHandler(), sourceprotocol.NewS7Handler(), sourceprotocol.NewKNXHandler()) {
		mounted = append(mounted, sourceruntime.Protocol{Name: string(h.Protocol()), Handler: sourceprotocol.NewFieldbusRuntime(h)})
	}
	opc, e := opcuaruntime.New(opcuaruntime.Config{PKIRoot: t.TempDir()}, nil)
	require.NoError(t, e)
	mounted = append(mounted, sourceruntime.Protocol{Name: "opcua", Handler: opc})
	edge, e := sourceruntime.New(mounted...)
	require.NoError(t, e)
	t.Cleanup(edge.Close)
	dir, e := os.MkdirTemp("", "t0-ipc-")
	require.NoError(t, e)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "runtime.sock")
	listener, e := net.Listen("unix", socket)
	require.NoError(t, e)
	server := &http.Server{Handler: edge}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return socket
}

func (l *nativeStreamLab) run(t *testing.T, d domain.SourceDefinition, ref string, opts string) (json.RawMessage, error) {
	t.Helper()
	id := l.next.Add(1)
	sid := fmt.Sprint(id)
	ctx := context.Background()
	d.Name = "Source " + sid
	d.RuntimeLocation = "local"
	d.Role = domain.ClientRole
	if d.Protocol == domain.OPCUA {
		d.DiscoverResourceRefs = []string{ref}
	}
	resources, e := l.runtime.Discover(ctx, id, d, domain.Credential{}, "")
	require.NoError(t, e)
	hostSource(t, l.store, id, d, resources)
	repoSource := repo.NewSourceStreamRepo(l.store)
	row, e := repoSource.Source(ctx, id)
	require.NoError(t, e)
	require.NoError(t, repoSource.ObserveSource(ctx, id, row.Revision, "healthy", "", nil))
	code := fmt.Sprintf(`module.exports=api=>{const src=api.sources.use({id:%q,resources:[%q]});api.stream.onRequest({id:"tick"},async()=>await src.read(%q,%s));}`, sid, ref, ref, opts)
	req := streamexec.ProgramRequest{Code: code, TimeoutMs: 5000, CheckOnly: true, Input: json.RawMessage("null"), Context: json.RawMessage("{}")}
	compiled, e := l.execute(ctx, req, nil)
	require.NoError(t, e)
	require.Empty(t, compiled.Error)
	manifest := compiled.Manifest
	_, snaps := hostManifest(sid, []string{ref})
	snaps[0].ConfigRevision = row.ConfigRevision
	doc, _ := json.Marshal(domain.StreamDefinition{Model: domain.ProgramAccess, Name: "reader", Script: domain.ScriptDefinition{Code: code, TimeoutMs: 5000}})
	stream, e := repoSource.SaveProgramV2(ctx, repo.Stream{Name: "Reader " + sid, Model: "program", Document: string(doc)}, 0, manifest)
	require.NoError(t, e)
	stream, ver, e := repoSource.StageProgramV2(ctx, stream.ID, stream.Revision, 0, string(doc), manifest, snaps)
	require.NoError(t, e)
	stream, e = repoSource.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, ver.ID)
	require.NoError(t, e)
	run := "reader-" + sid
	_, e = repoSource.ReserveRun(ctx, repo.StreamRun{ID: run, StreamID: stream.ID, VersionID: ver.ID, EntryID: "tick", Model: "program", Status: "processing", Summary: "{}"})
	require.NoError(t, e)
	host, e := l.service.ProgramV2Host(ctx, manifest, snaps, run, "tick", nil, false, nil, nil)
	require.NoError(t, e)
	req.CheckOnly = false
	req.EntryID = "tick"
	req.ExpectedManifest = &manifest
	req.Input = json.RawMessage("null")
	started := time.Now()
	out, e := l.execute(ctx, req, host)
	t.Logf("%s published Stream %s", ref, time.Since(started))
	if e == nil && out.Error != "" {
		e = fmt.Errorf("%s", out.Error)
	}
	if e == nil && d.Industrial != nil {
		var result struct {
			ResourceRef string
			Value       json.RawMessage
		}
		require.NoError(t, json.Unmarshal(out.Data, &result))
		require.Equal(t, ref, result.ResourceRef)
		return result.Value, nil
	}
	return out.Data, e
}
func TestNativeReadsThroughPublishedStreams(t *testing.T) {
	l := newStreamLab(t)
	t.Run("sinumerik-opcua", func(t *testing.T) {
		endpoint := os.Getenv("TIER0_SINUMERIK_FIXTURE")
		if endpoint == "" {
			t.Skip("requires the owned SINUMERIK OPC UA fixture")
		}
		const node = "ns=2;s=/Channel/Parameter/R"
		def := domain.SourceDefinition{Protocol: domain.OPCUA, Endpoint: endpoint, OPCUA: &domain.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", NodeIDs: []string{node}, SamplingIntervalMs: 1000}}
		result, e := l.run(t, def, "opcua:"+node, "{}")
		require.NoError(t, e)
		require.Contains(t, string(result), "27.125")
	})
	t.Run("fanuc-focas", func(t *testing.T) {
		if os.Getenv("TIER0_TEST_FOCAS_FIXTURE") != "installed" {
			cc, e := exec.LookPath("cc")
			if e != nil {
				t.Skip("requires a C compiler for the synthetic FOCAS ABI")
			}
			root := filepath.Join("..", "..", "industrialread", "cnc")
			helper := filepath.Join(t.TempDir(), "reader")
			build := exec.Command(cc, "-std=c99", "-I"+filepath.Join(root, "testdata", "focas"), filepath.Join(root, "focas-helper", "reader.c"), "-o", helper)
			out, e := build.CombinedOutput()
			require.NoError(t, e, "%s", out)
			t.Setenv("TIER0_FOCAS_READER", helper)
			t.Setenv("TIER0_FIXTURE_RELEASE", filepath.Join(t.TempDir(), "released"))
		}
		for _, point := range []string{"status", "program"} {
			raw, _ := json.Marshal(map[string]any{"points": []map[string]string{{"id": point, "address": point}}})
			result, e := l.run(t, domain.SourceDefinition{Protocol: domain.Fanuc, Endpoint: "tcp://127.0.0.1:8193", Industrial: raw}, "fanuc-focas:"+point, "{}")
			require.NoError(t, e)
			if point == "program" {
				require.Contains(t, string(result), "9007")
			} else {
				require.Contains(t, string(result), "motion")
			}
		}
	})

	cases := []struct {
		protocol, options, want string
		serve                   func(net.Conn) error
	}{
		{"serial-line", `{"points":[{"id":"p","address":"line"}]}`, `{"text":"0007"}`, func(c net.Conn) error { return frameSend(c, []byte("0007\r\n")) }},
		{"mc-slmp", `{"points":[{"id":"p","address":"D:100:word","count":2}]}`, `[4660,22136]`, func(c net.Conn) error {
			b, e := frameRead(c, 21)
			if e != nil {
				return e
			}
			if !bytes.Equal(b, frameHex("500000ffff03000c00100001040000640000a80200")) {
				return fmt.Errorf("MC request %x", b)
			}
			return frameSend(c, frameHex("d00000ffff03000600000034127856"))
		}},

		{"ethernet-ip", `{"slot":0,"points":[{"id":"p","address":"Temperature"}]}`, `{"cipType":196,"encoding":"little-endian","hex":"2a000000"}`, func(c net.Conn) error {
			b, e := frameRead(c, 28)
			if e != nil {
				return e
			}
			if b[0] != 0x65 {
				return fmt.Errorf("expected RegisterSession")
			}
			b[4] = 7
			if e = frameSend(c, b); e != nil {
				return e
			}
			h, e := frameRead(c, 24)
			if e != nil {
				return e
			}
			b, e = frameRead(c, int(binary.LittleEndian.Uint16(h[2:])))
			if e != nil {
				return e
			}
			if h[0] != 0x6f || !bytes.Contains(b, []byte("Temperature")) || !bytes.Contains(b, []byte{0x4c, 7, 0x91, 11}) {
				return fmt.Errorf("expected routed ReadTag: %x", b)
			}
			payload := frameHex("000000000000020000000000b2000a00cc000000c4002a000000")
			binary.LittleEndian.PutUint16(h[2:], uint16(len(payload)))
			return frameSend(c, append(h, payload...))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.protocol, func(t *testing.T) {
			address := frameServer(t, tc.serve)
			spec, _ := industrialread.Lookup(tc.protocol)
			data, e := l.run(t, domain.SourceDefinition{Protocol: domain.Protocol(tc.protocol), Endpoint: spec.Network + "://" + address, Industrial: json.RawMessage(tc.options)}, tc.protocol+":p", "{}")
			require.NoError(t, e)
			require.JSONEq(t, tc.want, string(data))
		})
	}
	t.Run("fins", func(t *testing.T) {
		sock, e := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, e)
		defer sock.Close()
		go func() {
			b := make([]byte, 100)
			n, a, e := sock.ReadFrom(b)
			if e != nil || n != 18 {
				return
			}
			p := append([]byte{}, b[:10]...)
			p[0] = 0xc0
			p[4], p[7] = p[7], p[4]
			sock.WriteTo(append(p, 1, 1, 0, 0, 0x12, 0x34), a)
		}()
		out, e := l.run(t, domain.SourceDefinition{Protocol: domain.FINS, Endpoint: "udp://" + sock.LocalAddr().String(), Industrial: json.RawMessage(`{"sourceNode":10,"destinationNode":20,"points":[{"id":"p","address":"DM:100"}]}`)}, "fins:p", "{}")
		require.NoError(t, e)
		require.JSONEq(t, "[4660]", string(out))
	})
	for _, instrument := range []string{"serial-line", "mt-sics", "modbus-rtu"} {
		t.Run(instrument, func(t *testing.T) {
			master, slave, e := pty.Open()
			if e != nil {
				t.Skip("pseudo terminal unavailable: ", e)
			}
			defer master.Close()
			defer slave.Close()
			dir := t.TempDir()
			t.Setenv("TIER0_SOURCE_SERIAL_DIR", dir)
			require.NoError(t, os.Symlink(slave.Name(), filepath.Join(dir, "fixture")))
			options := `{"points":[{"id":"p","address":"line"}]}`
			want := "0007"
			switch instrument {
			case "serial-line":
				go func() {
					for i := 0; i < 50; i++ {
						if _, e := master.Write([]byte("0007\r\n")); e != nil {
							return
						}
						time.Sleep(30 * time.Millisecond)
					}
				}()
			case "mt-sics":
				options = `{"points":[{"id":"p","address":"weight"}]}`
				want = "stable"
				go func() {
					b := make([]byte, 4)
					if _, e := io.ReadFull(master, b); e == nil && string(b) == "SI\r\n" {
						master.Write([]byte("S S 001.230 kg\r\n"))
					}
				}()
			case "modbus-rtu":
				options = `{"unitId":1,"points":[{"id":"p","address":"holding:0","count":2}]}`
				want = "4660"
				go func() {
					b := make([]byte, 8)
					if _, e := io.ReadFull(master, b); e == nil && bytes.Equal(b, frameHex("010300000002c40b")) {
						master.Write(frameHex("010304123456788107"))
					}
				}()
			}
			out, e := l.run(t, domain.SourceDefinition{Protocol: domain.Protocol(instrument), Endpoint: "serial://local/fixture", Industrial: json.RawMessage(options)}, instrument+":p", "{}")
			require.NoError(t, e)
			require.Contains(t, string(out), want)
		})
	}
	t.Run("heidenhain-lsv2", func(t *testing.T) {
		endpoint := frameServer(t, func(c net.Conn) error {
			b, e := frameRead(c, 12)
			if e != nil || string(b[4:]) != "A_LGDNC\x00" {
				return fmt.Errorf("invalid DNC handshake")
			}
			if e = frameSend(c, append([]byte{0, 0, 0, 0}, []byte("T_OK")...)); e != nil {
				return e
			}
			b, e = frameRead(c, 10)
			if e != nil || string(b[4:8]) != "R_RI" || b[9] != 23 {
				return fmt.Errorf("invalid read")
			}
			return frameSend(c, append([]byte{0, 0, 0, 2, 'S', '_', 'R', 'I'}, 0, 2))
		})
		out, e := l.run(t, domain.SourceDefinition{Protocol: domain.Heidenhain, Endpoint: "tcp://" + endpoint, Industrial: json.RawMessage(`{"points":[{"id":"p","address":"execution-state"}]}`)}, "heidenhain-lsv2:p", "{}")
		require.NoError(t, e)
		require.JSONEq(t, `{"code":2}`, string(out))
	})
	t.Run("kafka", func(t *testing.T) {
		ep := os.Getenv("TIER0_KAFKA_FIXTURE")
		if ep == "" {
			t.Skip("requires a disposable broker")
		}
		topic := os.Getenv("TIER0_KAFKA_TOPIC")
		ref := (kafkaread.Partition{Topic: topic, Partition: 0}).Ref()
		out, e := l.run(t, domain.SourceDefinition{Protocol: domain.Kafka, Endpoint: ep, Kafka: &kafkaread.Options{Partitions: []kafkaread.Partition{{Topic: topic, Partition: 0}}}}, ref, `{"limit":2}`)
		require.NoError(t, e)
		require.Contains(t, string(out), topic)
		require.Contains(t, string(out), "0007")
	})
}

func TestNativeIEC104PublishedStream(t *testing.T) {
	mux := server.NewMux()
	mux.HandleFunc(asdu.C_RD_NA_1, func(s *server.Session, r *asdu.ASDU) {
		_ = s.Send(s.Context(), asdu.New(asdu.CauseRequest, 1, asdu.MeasuredFloat{IOA: r.First().Address(), Value: 12.5}))
	})
	srv, e := server.New(mux, server.WithCommonAddrs(1))
	if e != nil {
		t.Fatal(e)
	}
	defer srv.Close()
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	go srv.Serve(l)
	lab := newStreamLab(t)
	v, e := lab.run(t, domain.SourceDefinition{Protocol: domain.IEC104, Endpoint: "tcp://" + l.Addr().String(), Industrial: json.RawMessage(`{"commonAddress":1,"points":[{"id":"p","address":"100"}]}`)}, "iec104:p", "{}")
	require.NoError(t, e)
	b, _ := json.Marshal(v)
	if !bytes.Contains(b, []byte("12.5")) {
		t.Fatalf("missing measured value: %s", b)
	}
}

func TestNativeSNMPPublishedStream(t *testing.T) {
	c, e := net.ListenPacket("udp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	done := make(chan error, 1)
	go func() {
		decoder := &gosnmp.GoSNMP{Version: gosnmp.Version3, SecurityModel: gosnmp.UserSecurityModel, MsgFlags: gosnmp.NoAuthNoPriv, SecurityParameters: &gosnmp.UsmSecurityParameters{UserName: "reader"}}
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
			packet.MsgFlags = gosnmp.NoAuthNoPriv
			packet.SecurityParameters = &gosnmp.UsmSecurityParameters{UserName: "reader", AuthoritativeEngineID: "\x80\x00\x00\x01\x02", AuthoritativeEngineBoots: 1, AuthoritativeEngineTime: 1}
			packet.ContextEngineID = "\x80\x00\x00\x01\x02"
			if i == 0 {
				packet.PDUType = gosnmp.Report
				packet.Variables = []gosnmp.SnmpPDU{{Name: ".1.3.6.1.6.3.15.1.1.4.0", Type: gosnmp.Counter32, Value: uint32(1)}}
			} else {
				if packet.PDUType != gosnmp.GetRequest || len(packet.Variables) != 1 || packet.Variables[0].Name != ".1.3.6.1.2.1.1.3.0" {
					done <- fmt.Errorf("expected sysUpTime GET")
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
	lab := newStreamLab(t)
	v, e := lab.run(t, domain.SourceDefinition{Protocol: domain.SNMP, Endpoint: "udp://" + c.LocalAddr().String(), Industrial: json.RawMessage(`{"securityName":"reader","points":[{"id":"p","address":"1.3.6.1.2.1.1.3.0"}]}`)}, "snmp:p", "{}")
	require.NoError(t, e)
	b, _ := json.Marshal(v)
	if !bytes.Contains(b, []byte("1234")) {
		t.Fatalf("missing uptime: %s", b)
	}
	if e = <-done; e != nil {
		t.Fatal(e)
	}
}

func TestModbusASCIIStream(t *testing.T) {
	lab := newStreamLab(t)
	t.Run("modbus-ascii", func(t *testing.T) {
		addr := frameServer(t, func(c net.Conn) error {
			frame, err := frameRead(c, 17)
			if err != nil {
				return err
			}
			if string(frame) != ":010300000002FA\r\n" {
				return fmt.Errorf("wrong ASCII request")
			}
			return frameSend(c, []byte(":01030412345678E4\r\n"))
		})
		got, err := lab.run(t, domain.SourceDefinition{Protocol: domain.ModbusRTU, Endpoint: "tcp://" + addr, Industrial: json.RawMessage(`{"unitId":1,"framing":"ascii","points":[{"id":"ascii","address":"holding:0","count":2}]}`)}, "modbus-rtu:ascii", "{}")
		require.NoError(t, err)
		require.Contains(t, string(got), "4660")
	})
}

func TestNativeIndustrialWatchInputsSupportsSourceOwnedProtocols(t *testing.T) {
	master, slave, err := pty.Open()
	require.NoError(t, err)
	defer master.Close()
	defer slave.Close()
	dir := t.TempDir()
	t.Setenv("TIER0_SOURCE_SERIAL_DIR", dir)
	require.NoError(t, os.Symlink(slave.Name(), filepath.Join(dir, "fixture")))
	stopFixture := make(chan struct{})
	defer close(stopFixture)
	go func() {
		for {
			select {
			case <-stopFixture:
				return
			default:
			}
			if _, err := master.Write([]byte("0007\r\n")); err != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	lab := newStreamLab(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	created, err := lab.service.CreateSource(ctx, domain.SourceDefinition{
		Name: "serial watch", Protocol: domain.SerialLine, Endpoint: "serial://local/fixture",
		RuntimeLocation: "local", Industrial: json.RawMessage(`{"points":[{"id":"p","address":"line"}]}`),
	}, 0)
	require.NoError(t, err)
	id, revision := created["id"].(int64), created["configRevision"].(int64)
	var received domain.SourceInput
	err = lab.service.WatchInputs(ctx, id, revision, []string{"serial-line:p"}, 0, func(input domain.SourceInput) error {
		received = input
		cancel()
		return context.Canceled
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, "serial-line:p", received.ResourceRef)
	raw, err := json.Marshal(received.Data)
	require.NoError(t, err)
	require.Contains(t, string(raw), "0007")
}

func TestPublishedNativeDuplex(t *testing.T) {
	if os.Getenv("TIER0_DUPLEX_CASES") == "" {
		t.Skip("requires isolated duplex protocol endpoints")
	}
	lab := newStreamLab(t)
	domain.RunDuplexFixture(t, lab.runtime)
}
