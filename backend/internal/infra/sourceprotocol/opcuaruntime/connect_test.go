package opcuaruntime

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"

	"backend/internal/domain/sourcestream"
)

// countingLease is a lease whose invalidations the tests count.
type countingLease struct {
	count chan struct{}
}

func newCountingLease() (*Lease, *countingLease) {
	lease := &countingLease{count: make(chan struct{}, 8)}
	return &Lease{Generation: 1, Invalidate: func() { lease.count <- struct{}{} }}, lease
}

func (l *countingLease) invalidatedWithin(t *testing.T, wait time.Duration) bool {
	t.Helper()
	select {
	case <-l.count:
		return true
	case <-time.After(wait):
		return false
	}
}

func (l *countingLease) drained(t *testing.T) int {
	t.Helper()
	n := 0
	for {
		select {
		case <-l.count:
			n++
		default:
			return n
		}
	}
}

// selfSignedPair generates one RSA certificate pair the way a device would
// ship one.
func devicePair(t *testing.T, uri string) (certPEM, keyPEM []byte) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	parsed, err := url.Parse(uri)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "parity-device"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageContentCommitment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		URIs:         []*url.URL{parsed},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

func parseTestKey(t *testing.T, pemBytes []byte) *rsa.PrivateKey {
	t.Helper()
	block, _ := pem.Decode(pemBytes)
	require.NotNil(t, block)
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	rsaKey, ok := key.(*rsa.PrivateKey)
	require.True(t, ok)
	return rsaKey
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	return int(port)
}

// startGOPCUAFixture runs a gopcua server with a parity namespace. Secure
// fixtures add a Basic256Sha256 Sign endpoint beside the None discovery
// endpoint and return the certificate PEM the Source would pin.
func startGOPCUAFixture(t *testing.T, secure bool) (endpoint string, pinnedPEM string, variable *ua.NodeID) {
	t.Helper()

	const attempts = 5
	for range attempts {
		port := freePort(t)
		options := []server.Option{
			server.EndPoint("127.0.0.1", port),
			server.EnableSecurity(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone),
			server.EnableAuthMode(ua.UserTokenTypeAnonymous),
		}
		var certPEM []byte
		if secure {
			keyPEM := []byte{}
			certPEM, keyPEM = devicePair(t, "urn:tier0:parity:fixture")
			options = append(options,
				server.Certificate(parseTestCertificateDER(t, certPEM)),
				server.PrivateKey(parseTestKey(t, keyPEM)),
				server.EnableSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSign),
			)
		}

		s := server.New(options...)
		ns := server.NewNodeNameSpace(s, "urn:tier0:parity")
		s.AddNamespace(ns)
		node := ns.AddNewVariableStringNode("parity", "ok")

		ctx, cancel := context.WithCancel(context.Background())
		if err := s.Start(ctx); err != nil {
			cancel()
			_ = s.Close()
			t.Logf("fixture did not start on port %d, retrying: %v", port, err)
			continue
		}
		t.Cleanup(func() {
			cancel()
			_ = s.Close()
		})
		return fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), string(certPEM), node.ID()
	}
	t.Fatal("no port survived long enough to start the fixture")
	return "", "", nil
}

func parseTestCertificateDER(t *testing.T, certPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	return block.Bytes
}

// connectBody builds a client-role request for the fixtures.
func connectBody(endpoint string, securityMode, securityPolicy, pinnedPEM string, credential sourcestream.Credential) Request {
	return Request{
		SourceID:   7,
		Definition: sourcestream.SourceDefinition{Protocol: sourcestream.OPCUA, Endpoint: endpoint, OPCUA: &sourcestream.OPCUAOptions{ServerCertificate: pinnedPEM, SecurityMode: securityMode, SecurityPolicy: securityPolicy}},
		Credential: credential,
	}
}

func requireFailureCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	require.Error(t, err)
	failure, ok := err.(*Error)
	require.True(t, ok, "expected a coded *Error, got %T: %v", err, err)
	require.Equal(t, code, failure.Code)
	return failure
}

// requireUntrusted asserts the certificate rejection diagnostic of both
// certificate checks: the node-opcua status the Node adapter reported.
func requireUntrusted(t *testing.T, err error) *Error {
	t.Helper()
	failure := requireFailureCode(t, err, codeDeviceConnectFailed)
	require.NotNil(t, failure.Diagnostic, "certificate rejection must carry the library status")
	require.Equal(t, "BadCertificateUntrusted", failure.Diagnostic.Code)
	return failure
}

func TestConnectNonePolicySession(t *testing.T) {
	endpoint, _, variable := startGOPCUAFixture(t, false)
	lease, counter := newCountingLease()

	pkiRoot := t.TempDir()
	conn, err := newGOPCUAConnector(store{root: pkiRoot}).Connect(context.Background(), connectBody(endpoint, "None", "None", "", sourcestream.Credential{}), *lease)
	require.NoError(t, err)
	entries, err := os.ReadDir(pkiRoot)
	require.NoError(t, err)
	require.Empty(t, entries)

	// Read the fixture variable through the returned connection.
	values, err := conn.Read(context.Background(), &ua.ReadValueID{NodeID: variable})
	require.NoError(t, err)
	require.Len(t, values, 1)
	require.Equal(t, "ok", values[0].Value.Value())

	// Browse the server's address space. The fixture variable itself sits in
	// the namespace map without hierarchy references, so browse the root
	// folder, whose forward hierarchical references exist on every server.
	browsed, err := conn.Browse(context.Background(), &ua.BrowseDescription{
		NodeID:          ua.NewNumericNodeID(0, id.RootFolder),
		BrowseDirection: ua.BrowseDirectionForward,
		ReferenceTypeID: ua.NewNumericNodeID(0, id.HierarchicalReferences),
		IncludeSubtypes: true,
		NodeClassMask:   uint32(ua.NodeClassAll),
		ResultMask:      63,
	})
	require.NoError(t, err)
	require.Equal(t, ua.StatusOK, browsed.StatusCode)
	require.NotEmpty(t, browsed.References)

	namespaces, err := conn.NamespaceArray(context.Background())
	require.NoError(t, err)
	require.Contains(t, namespaces, "http://opcfoundation.org/UA/")
	require.Contains(t, namespaces, "urn:tier0:parity")

	// Close is idempotent; closing reports the lease invalid, which the
	// pool tolerates on an entry it retires anyway.
	require.NoError(t, conn.Close(context.Background()))
	require.NoError(t, conn.Close(context.Background()))
	require.True(t, counter.invalidatedWithin(t, 5*time.Second), "closing the connection must invalidate the lease")
}

func TestConnectServerShutdownInvalidatesLease(t *testing.T) {
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	s := server.New(server.EndPoint("127.0.0.1", port), server.EnableSecurity(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone), server.EnableAuthMode(ua.UserTokenTypeAnonymous))
	ns := server.NewNodeNameSpace(s, "urn:tier0:parity")
	s.AddNamespace(ns)
	ns.AddNewVariableStringNode("parity", "ok")
	require.NoError(t, s.Start(ctx))
	t.Cleanup(func() {
		cancel()
		_ = s.Close()
	})
	endpoint := fmt.Sprintf("opc.tcp://127.0.0.1:%d", port)

	lease, counter := newCountingLease()
	conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(), connectBody(endpoint, "None", "None", "", sourcestream.Credential{}), *lease)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	// The device disappears: no request is in flight, yet the loss must
	// invalidate the lease so the pool reconnects.
	cancel()
	_ = s.Close()
	require.True(t, counter.invalidatedWithin(t, 10*time.Second), "lease must be invalidated when the device disappears")

	// The connection reports itself unusable on the next request.
	_, err = conn.Read(context.Background(), &ua.ReadValueID{NodeID: ua.NewNumericNodeID(0, id.Server_ServerStatus)})
	require.Error(t, err)
}

func TestConnectTransportFailures(t *testing.T) {
	t.Run("address unreachable", func(t *testing.T) {
		port := freePort(t)
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody(fmt.Sprintf("opc.tcp://127.0.0.1:%d", port), "None", "None", "", sourcestream.Credential{}),
			Lease{})
		failure := requireFailureCode(t, err, codeDeviceConnectFailed)
		require.NotNil(t, failure.Diagnostic, "transport failure must carry the library error")
		require.Equal(t, "ECONNREFUSED", failure.Diagnostic.Code)
		require.Nil(t, conn)
	})

	t.Run("endpoint does not exist", func(t *testing.T) {
		endpoint, _, _ := startGOPCUAFixture(t, false)
		// The fixture only offers None; a secured selection finds nothing.
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody(endpoint, "Sign", "Basic256Sha256", "", sourcestream.Credential{}),
			Lease{})
		failure := requireFailureCode(t, err, codeDeviceConnectFailed)
		require.NotNil(t, failure.Diagnostic)
		require.Contains(t, failure.Diagnostic.Message, "no matching endpoint")
		require.Nil(t, conn)
	})
}

func TestConnectCertificatePinning(t *testing.T) {
	endpoint, fixturePEM, _ := startGOPCUAFixture(t, true)
	require.NotEmpty(t, fixturePEM, "secure fixture must return its certificate")

	t.Run("pinned certificate mismatch", func(t *testing.T) {
		otherPEM, _ := devicePair(t, "urn:tier0:parity:other")
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody(endpoint, "Sign", "Basic256Sha256", string(otherPEM), sourcestream.Credential{}),
			Lease{})
		requireUntrusted(t, err)
		require.Nil(t, conn)
	})

	t.Run("secured mode without pinned certificate", func(t *testing.T) {
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody(endpoint, "Sign", "Basic256Sha256", "", sourcestream.Credential{}),
			Lease{})
		requireUntrusted(t, err)
		require.Nil(t, conn)
	})

	t.Run("pinned certificate matches", func(t *testing.T) {
		lease, counter := newCountingLease()
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody(endpoint, "Sign", "Basic256Sha256", fixturePEM, sourcestream.Credential{}), *lease)
		require.NoError(t, err)
		require.NoError(t, conn.Close(context.Background()))

		// Only the closing invalidation may have arrived, never an earlier
		// certificate failure.
		require.GreaterOrEqual(t, counter.drained(t), 1)
	})
}

// TestConnectNoneModeIgnoresPinnedCertificate pins the experiment where
// node-opcua 2.186.17 connected a None channel while carrying any
// serverCertificate, matching or not: the None endpoint announces no
// certificate, and a pinned one stays unused.
func TestConnectNoneModeIgnoresPinnedCertificate(t *testing.T) {
	endpoint, _, variable := startGOPCUAFixture(t, false)
	unrelatedPEM, _ := devicePair(t, "urn:tier0:parity:unrelated")

	lease, counter := newCountingLease()
	conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
		connectBody(endpoint, "None", "None", string(unrelatedPEM), sourcestream.Credential{}), *lease)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	values, err := conn.Read(context.Background(), &ua.ReadValueID{NodeID: variable})
	require.NoError(t, err)
	require.Len(t, values, 1)
	require.Equal(t, "ok", values[0].Value.Value())
	require.Zero(t, counter.drained(t), "a working session must not invalidate its lease")
}

// TestConnectSessionTimeoutOutlastsPoolIdle pins the keep-alive replacement:
// gopcua has no session keep-alive, so the requested session timeout must be
// accepted by the server beyond the pool's idle retirement, or the next
// operation on a parked connection fails against a session the device closed.
func TestConnectSessionTimeoutOutlastsPoolIdle(t *testing.T) {
	endpoint, _, _ := startGOPCUAFixture(t, false)

	conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
		connectBody(endpoint, "None", "None", "", sourcestream.Credential{}), Lease{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	gc, ok := conn.(*gopcuaConnection)
	require.True(t, ok, "expected the gopcua connection implementation")
	session := gc.client.Session()
	require.NotNil(t, session)
	require.GreaterOrEqual(t, session.RevisedTimeout(), defaultIdle,
		"the device must keep the session longer than the pool parks it")
}

func TestConnectConfiguredSessionTimeout(t *testing.T) {
	endpoint, _, _ := startGOPCUAFixture(t, false)
	pool := newSessionPool(newGOPCUAConnector(store{root: t.TempDir()}), defaultIdle, 0)
	defer pool.Close(context.Background())
	body := connectBody(endpoint, "None", "None", "", sourcestream.Credential{})
	body.Definition.OPCUA.SessionTimeoutMs = 500
	require.NoError(t, pool.Run(context.Background(), body, func(conn connection, _ context.Context) error {
		require.Equal(t, 500*time.Millisecond, conn.RevisedTimeout())
		return nil
	}, false))
	waitFor(t, func() bool { return entryCountOf(pool) == 0 })

	// This server revises requests outside its supported range to one minute.
	body.Definition.OPCUA.SessionTimeoutMs = 1
	require.NoError(t, pool.Run(context.Background(), body, func(conn connection, _ context.Context) error {
		require.Equal(t, time.Minute, conn.RevisedTimeout())
		return nil
	}, false))
}

func TestConnectPinnedPEMValidation(t *testing.T) {
	cases := []struct {
		name string
		pem  string
	}{
		{"two blocks", "-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n"},
		{"not a certificate block", "-----BEGIN PUBLIC KEY-----\nMA==\n-----END PUBLIC KEY-----\n"},
		{"trailing garbage", "-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\nextra\n"},
		{"broken der", "-----BEGIN CERTIFICATE-----\nbm90IGEgY2VydAo=\n-----END CERTIFICATE-----\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
				connectBody("opc.tcp://127.0.0.1:4840", "None", "None", c.pem, sourcestream.Credential{}),
				Lease{})
			requireFailureCode(t, err, codeProtocolFailed)
			require.Nil(t, conn)
		})
	}

	t.Run("oversized pem", func(t *testing.T) {
		pem := "-----BEGIN CERTIFICATE-----\n" + strings.Repeat("MA==\n", 65536/5+2) + "-----END CERTIFICATE-----\n"
		require.Greater(t, len(pem), maxServerCertificatePEM)
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody("opc.tcp://127.0.0.1:4840", "None", "None", pem, sourcestream.Credential{}),
			Lease{})
		requireFailureCode(t, err, codeProtocolFailed)
		require.Nil(t, conn)
	})
}

func TestConnectSecurityUnsupported(t *testing.T) {
	for _, policy := range []string{"Basic192", "Basic256Rsa15", "PubSub_Aes128_CTR", "Invalid"} {
		t.Run(policy, func(t *testing.T) {
			conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
				// No endpoint needed: the unsupported policy fails before any
				// network traffic, under a name validateClient accepts.
				connectBody("opc.tcp://127.0.0.1:4840", "Sign", policy, "", sourcestream.Credential{}),
				Lease{})
			requireFailureCode(t, err, codeSecurityUnsupported)
			require.Nil(t, conn)
		})
	}
}

func TestConnectCredentialChecks(t *testing.T) {
	certPEM, keyPEM := devicePair(t, "urn:tier0:parity:user")

	t.Run("certificate without private key", func(t *testing.T) {
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody("opc.tcp://127.0.0.1:4840", "Sign", "Basic256Sha256", "", sourcestream.Credential{Values: map[string]string{"clientCertificatePem": string(certPEM)}}),
			Lease{})
		requireFailureCode(t, err, codeCredentialInvalid)
		require.Nil(t, conn)
	})

	t.Run("private key without certificate", func(t *testing.T) {
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody("opc.tcp://127.0.0.1:4840", "Sign", "Basic256Sha256", "", sourcestream.Credential{Values: map[string]string{"clientPrivateKeyPem": string(keyPEM)}}),
			Lease{})
		requireFailureCode(t, err, codeCredentialInvalid)
		require.Nil(t, conn)
	})

	t.Run("identity on a None channel", func(t *testing.T) {
		conn, err := newGOPCUAConnector(store{root: t.TempDir()}).Connect(context.Background(),
			connectBody("opc.tcp://127.0.0.1:4840", "None", "None", "", sourcestream.Credential{Values: map[string]string{
				"clientCertificatePem": string(certPEM), "clientPrivateKeyPem": string(keyPEM),
			}}),
			Lease{})
		requireFailureCode(t, err, codeCredentialInvalid)
		require.Nil(t, conn)
	})
}

// parityStats is the fixture's /stats answer.
type parityStats struct {
	CreateSession    int `json:"createSession"`
	SessionActivated int `json:"sessionActivated"`
}

// parityFixture is one running node_opcua_parity_server.mjs process.
type parityFixture struct {
	endpoint string
	nodes    map[string]string
	statsURL string

	cmd  *exec.Cmd
	done chan struct{}
}

func startParityFixture(t *testing.T, node, script, nodeModules, certPath, keyPath string, port int) *parityFixture {
	t.Helper()

	// Node's ESM resolver ignores NODE_PATH, so the fixture runs from a
	// temporary directory whose node_modules links to the configured one.
	home := t.TempDir()
	require.NoError(t, os.Symlink(nodeModules, filepath.Join(home, "node_modules")))
	raw, err := os.ReadFile(script)
	require.NoError(t, err)
	scriptCopy := filepath.Join(home, filepath.Base(script))
	require.NoError(t, os.WriteFile(scriptCopy, raw, 0o600))

	cmd := exec.Command(node, scriptCopy,
		"--port", fmt.Sprint(port),
		"--certificate-file", certPath,
		"--private-key-file", keyPath,
		"--username", "parity", "--password", "secret",
	)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	ready := make(chan map[string]any, 1)
	stderrDone := make(chan struct{}, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 64*1024), 1024*1024)
		for scanner.Scan() {
			var payload map[string]any
			if json.Unmarshal(scanner.Bytes(), &payload) == nil && payload["ready"] == true {
				ready <- payload
				return
			}
		}
		close(ready)
	}()
	go func() {
		dump, _ := io.ReadAll(stderr)
		if len(dump) > 0 {
			t.Logf("parity fixture stderr: %s", dump)
		}
		stderrDone <- struct{}{}
	}()

	select {
	case payload := <-ready:
		endpoint, _ := payload["endpoint"].(string)
		require.NotEmpty(t, endpoint, "fixture must report its endpoint")
		statsPort, _ := payload["statsPort"].(float64)
		require.NotZero(t, statsPort, "fixture must report its stats port")
		nodes := map[string]string{}
		if raw, ok := payload["nodes"].(map[string]any); ok {
			for name, value := range raw {
				nodes[name], _ = value.(string)
			}
		}
		fx := &parityFixture{
			endpoint: endpoint,
			nodes:    nodes,
			statsURL: fmt.Sprintf("http://127.0.0.1:%d/stats", int(statsPort)),
			cmd:      cmd,
			done:     make(chan struct{}),
		}
		go func() { _, _ = cmd.Process.Wait(); close(fx.done) }()
		t.Cleanup(fx.stop)
		return fx
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("parity fixture did not become ready on port %d", port)
	}
	return nil
}

func (f *parityFixture) stop() {
	select {
	case <-f.done:
		return
	default:
	}
	_ = f.cmd.Process.Signal(os.Interrupt)
	select {
	case <-f.done:
	case <-time.After(10 * time.Second):
		_ = f.cmd.Process.Kill()
		<-f.done
	}
}

func (f *parityFixture) stats(t *testing.T) parityStats {
	t.Helper()

	response, err := http.Get(f.statsURL)
	require.NoError(t, err)
	defer response.Body.Close()
	var stats parityStats
	require.NoError(t, json.NewDecoder(response.Body).Decode(&stats))
	return stats
}

func parityNodeID(t *testing.T, fixture *parityFixture, name string) *ua.NodeID {
	t.Helper()
	nodeID, err := ua.ParseNodeID(fixture.nodes[name])
	require.NoError(t, err)
	return nodeID
}

// TestConnectNodeOPCUAParity exercises the gopcua connector against a real
// node-opcua server, the implementation it replaces. Point
// TEST_SOURCE_OPCUA_PARITY_NODE_MODULES at a node_modules directory
// containing node-opcua; the test starts the committed fixture script from
// testdata/ itself and drives it through both security modes, wrong
// credentials and a rotated server certificate.
func TestConnectNodeOPCUAParity(t *testing.T) {
	nodeModules := os.Getenv("TEST_SOURCE_OPCUA_PARITY_NODE_MODULES")
	if nodeModules == "" {
		t.Skip("set TEST_SOURCE_OPCUA_PARITY_NODE_MODULES to a node_modules directory containing node-opcua to run the parity fixture")
	}
	node, err := exec.LookPath("node")
	require.NoError(t, err, "node must be on PATH for the parity fixture")
	_, err = os.Stat(filepath.Join(nodeModules, "node-opcua", "package.json"))
	require.NoError(t, err, "TEST_SOURCE_OPCUA_PARITY_NODE_MODULES must contain node-opcua")

	script, err := filepath.Abs(filepath.Join("testdata", "node_opcua_parity_server.mjs"))
	require.NoError(t, err)

	dir := t.TempDir()
	certAPEM, keyAPEM := devicePair(t, "urn:tier0:parity:server-a")
	certBPEM, keyBPEM := devicePair(t, "urn:tier0:parity:server-b")
	writeFile := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, content, 0o600))
		return path
	}
	certAPath := writeFile("server-a.pem", certAPEM)
	keyAPath := writeFile("server-a.key", keyAPEM)
	certBPath := writeFile("server-b.pem", certBPEM)
	keyBPath := writeFile("server-b.key", keyBPEM)

	port := freePort(t)
	fixture := startParityFixture(t, node, script, nodeModules, certAPath, keyAPath, port)
	connector := newGOPCUAConnector(store{root: filepath.Join(dir, "pki")})

	// Both security modes of the pinned Basic256Sha256 endpoint connect,
	// authenticate with username and password and read a value.
	for _, securityMode := range []string{"Sign", "SignAndEncrypt"} {
		t.Run(securityMode, func(t *testing.T) {
			lease, counter := newCountingLease()
			conn, err := connector.Connect(context.Background(), connectBody(fixture.endpoint, securityMode, "Basic256Sha256", string(certAPEM), sourcestream.Credential{Kind: "basic", Username: "parity", Secret: "secret"}), *lease)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close(context.Background()) })

			values, err := conn.Read(context.Background(), &ua.ReadValueID{NodeID: parityNodeID(t, fixture, "constant")})
			require.NoError(t, err)
			require.Len(t, values, 1)
			require.EqualValues(t, 42, values[0].Value.Value())

			require.Zero(t, counter.drained(t), "a working session must not invalidate its lease")
		})
	}

	// Wrong credentials fail the session, not the transport.
	t.Run("wrong password", func(t *testing.T) {
		conn, err := connector.Connect(context.Background(), connectBody(fixture.endpoint, "Sign", "Basic256Sha256", string(certAPEM), sourcestream.Credential{Kind: "basic", Username: "parity", Secret: "nope"}), Lease{})
		failure := requireFailureCode(t, err, codeDeviceSessionFailed)
		require.NotNil(t, failure.Diagnostic)
		require.Nil(t, conn)
	})

	// The device rotates its certificate while the Source still pins the
	// old one: the connection is refused, and the fixture proves the client
	// never reached session activation.
	fixture.stop()
	rotated := startParityFixture(t, node, script, nodeModules, certBPath, keyBPath, port)
	conn, err := connector.Connect(context.Background(), connectBody(rotated.endpoint, "Sign", "Basic256Sha256", string(certAPEM), sourcestream.Credential{Kind: "basic", Username: "parity", Secret: "secret"}), Lease{})
	requireUntrusted(t, err)
	require.Nil(t, conn)

	stats := rotated.stats(t)
	require.Zero(t, stats.CreateSession, "a rejected client must not create a session")
	require.Zero(t, stats.SessionActivated, "a rejected client must not activate a session")
}

// TestConnectIdleSessionStaysUsable drives the real node-opcua server, which
// enforces the negotiated session timeout (node-opcua 2.186.17 closed a
// 30s-idle session and the next read answered BadSessionIDInvalid), through
// the corrected keep-alive replacement: parked past the old timeout but
// within the pool's idle retirement, the same connection must still read.
func TestConnectIdleSessionStaysUsable(t *testing.T) {
	nodeModules := os.Getenv("TEST_SOURCE_OPCUA_PARITY_NODE_MODULES")
	if nodeModules == "" {
		t.Skip("set TEST_SOURCE_OPCUA_PARITY_NODE_MODULES to a node_modules directory containing node-opcua to run the parity fixture")
	}
	node, err := exec.LookPath("node")
	require.NoError(t, err, "node must be on PATH for the parity fixture")
	_, err = os.Stat(filepath.Join(nodeModules, "node-opcua", "package.json"))
	require.NoError(t, err, "TEST_SOURCE_OPCUA_PARITY_NODE_MODULES must contain node-opcua")

	script, err := filepath.Abs(filepath.Join("testdata", "node_opcua_parity_server.mjs"))
	require.NoError(t, err)

	dir := t.TempDir()
	certPEM, keyPEM := devicePair(t, "urn:tier0:parity:server-a")
	certPath := filepath.Join(dir, "server-a.pem")
	keyPath := filepath.Join(dir, "server-a.key")
	require.NoError(t, os.WriteFile(certPath, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))

	port := freePort(t)
	fixture := startParityFixture(t, node, script, nodeModules, certPath, keyPath, port)
	connector := newGOPCUAConnector(store{root: filepath.Join(dir, "pki")})

	lease, counter := newCountingLease()
	conn, err := connector.Connect(context.Background(), connectBody(fixture.endpoint, "Sign", "Basic256Sha256", string(certPEM), sourcestream.Credential{Kind: "basic", Username: "parity", Secret: "secret"}), *lease)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	gc, ok := conn.(*gopcuaConnection)
	require.True(t, ok, "expected the gopcua connection implementation")
	session := gc.client.Session()
	require.NotNil(t, session)
	require.GreaterOrEqual(t, session.RevisedTimeout(), defaultIdle,
		"the device must keep the session longer than the pool parks it")

	// Park the connection past the Node adapter's 30s requested timeout but
	// well within the pool's 60s idle retirement, then use it again.
	t.Logf("parking the connection for %v (revised timeout %v)", idlePark, session.RevisedTimeout())
	time.Sleep(idlePark)
	values, err := conn.Read(context.Background(), &ua.ReadValueID{NodeID: parityNodeID(t, fixture, "constant")})
	require.NoError(t, err, "a parked connection must stay usable until the pool retires it")
	require.Len(t, values, 1)
	require.EqualValues(t, 42, values[0].Value.Value())
	require.Zero(t, counter.drained(t), "an idle session must not be torn down while parked")
}

// idlePark parks a connection past the Node adapter's 30s requested session
// timeout, the window where the device used to close the session, while
// staying inside the pool's idle retirement.
const idlePark = 45 * time.Second
