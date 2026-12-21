package opcuaruntime

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
)

// selfSignedCertificate builds the server identity the secure endpoints
// advertise; GetEndpoints only reads descriptions, so nothing is trusted.
func selfSignedCertificate(t *testing.T) (certDER []byte, key *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "Tier0-Endpoint-Test"},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		URIs:         []*url.URL{{Scheme: "urn", Opaque: "tier0:endpoint-test:server"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	certDER, err = x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("certificate: %v", err)
	}
	return certDER, key
}

// startTestServer brings a gopcua server up on a free local port.
func startTestServer(t *testing.T, opts ...server.Option) (*server.Server, string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	opts = append([]server.Option{server.EndPoint("127.0.0.1", port)}, opts...)
	srv := server.New(opts...)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); _ = srv.Close() })
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("start server: %v", err)
	}
	return srv, "opc.tcp://127.0.0.1:" + strconv.Itoa(port)
}

func TestEndpointSecurityFindsBasic256Sha256(t *testing.T) {
	certDER, key := selfSignedCertificate(t)
	_, endpoint := startTestServer(t,
		server.Certificate(certDER),
		server.PrivateKey(key),
		server.EnableSecurity("Basic256Sha256", ua.MessageSecurityModeSignAndEncrypt),
	)
	result, err := endpointSecurity(context.Background(), endpoint)
	if err != nil {
		t.Fatalf("endpointSecurity returned %v", err)
	}
	want := `{"endpoint":"` + endpoint + `","securityMode":"SignAndEncrypt","securityPolicy":"Basic256Sha256"}`
	if string(result) != want {
		t.Fatalf("result:\n got %s\nwant %s", result, want)
	}
}

func TestEndpointSecurityReportsUnsupported(t *testing.T) {
	_, endpoint := startTestServer(t, server.EnableSecurity("None", ua.MessageSecurityModeNone))
	_, err := endpointSecurity(context.Background(), endpoint)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != codeSecurityUnsupported {
		t.Fatalf("endpointSecurity returned %v", err)
	}
}

func TestEndpointSecurityReportsConnectFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = endpointSecurity(ctx, "opc.tcp://127.0.0.1:"+strconv.Itoa(port))
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != codeDeviceConnectFailed {
		t.Fatalf("endpointSecurity returned %v", err)
	}
	if failure.Diagnostic == nil || failure.Diagnostic.Code != "ECONNREFUSED" {
		t.Fatalf("diagnostic: %+v", failure.Diagnostic)
	}
}

func TestEndpointSecurityRejectsInvalidAddresses(t *testing.T) {
	for _, endpoint := range []string{
		"http://127.0.0.1:4840",
		"opc.tcp:",
		"opc.tcp://user:secret@127.0.0.1:4840",
		"opc.tcp://127.0.0.1:4840?x=1",
		"opc.tcp://127.0.0.1:4840#frag",
		"opc.tcp://user@127.0.0.1:4840",
	} {
		result, err := endpointSecurity(context.Background(), endpoint)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != codeProtocolFailed || result != nil {
			t.Fatalf("endpointSecurity(%q) returned (%s, %v)", endpoint, result, err)
		}
	}
}
