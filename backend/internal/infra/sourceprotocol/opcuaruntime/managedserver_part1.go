package opcuaruntime

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"

	"backend/internal/domain/sourcestream"
)

// managedServer is the OPC UA Server role of the adapter: one listener serves
// every leased Source, each with its own account and namespace subtree, so a
// remote client authenticated for one Source can never reach another.
type managedServer struct {
	cfg   Config
	store store

	mu               sync.Mutex
	server           *server.Server
	namespace        *managedNamespace
	sources          map[int64]*managedSource
	identities       map[string]int64
	identityChannels map[string]*uasc.SecureChannel
	started          bool
	closed           bool
	stop             chan struct{}
	stopOnce         sync.Once

	privateKey  *rsa.PrivateKey
	certificate []byte
	hostname    string
	port        int
}

// managedSource is one leased Source and its account.
type managedSource struct {
	sourceID     int64
	definition   sourcestream.SourceDefinition
	credential   sourcestream.Credential
	username     string
	signature    string
	expiresAt    time.Time
	folder       *ua.NodeID
	role         *ua.NodeID
	points       map[string]*managedPoint
	watchers     map[*managedWatcher]struct{}
	accessPolicy string
}

// managedPoint is one declared node with its cached value.
type managedPoint struct {
	node      sourcestream.OPCUAServerNode
	nodeID    *ua.NodeID
	method    bool
	value     *ua.DataValue
	updatedAt time.Time
}

// managedWatcher buffers the events of one watch stream.
type managedWatcher struct {
	ids     map[string]bool
	pending []watchEvent
	wake    chan struct{}
}

// NewManagedServer builds the OPC UA Server role. It starts listening lazily on
// the first probe, discovery or sync.
func NewManagedServer(cfg Config) (serverRole, error) {
	if cfg.PKIRoot == "" {
		return nil, errors.New("opcua: pki root is required")
	}
	port := cfg.ManagedPort
	if port == 0 {
		port = 4841
	}
	hostname := cfg.ManagedHostname
	if hostname == "" {
		hostname = "source-opcua"
	}
	lease := cfg.ManagedLease
	if lease == 0 {
		lease = 30 * time.Second
	}
	cfg.ManagedPort, cfg.ManagedHostname, cfg.ManagedLease = port, hostname, lease
	// The server identity is prepared when the role first starts, not at
	// process start: a certificate volume that cannot be written must not take
	// the client-role adapters down with it.
	return &managedServer{
		cfg: cfg, store: store{root: cfg.PKIRoot},
		sources: map[int64]*managedSource{}, identities: map[string]int64{},
		identityChannels: map[string]*uasc.SecureChannel{},
		hostname:         hostname, port: port,
		stop: make(chan struct{}),
	}, nil
}

// loadOrCreateServerIdentity keeps one stable server certificate so remote
// clients trust it across restarts.
func loadOrCreateServerIdentity(dir, hostname string) ([]byte, *rsa.PrivateKey, error) {
	certPath := filepath.Join(dir, "certificate.pem")
	keyPath := filepath.Join(dir, "private-key.pem")
	if certificate, key, err := readServerIdentity(certPath, keyPath); err == nil {
		return certificate, key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Tier0-" + hostname, Organization: []string{"Tier0"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{hostname},
		URIs:                  []*url.URL{{Scheme: "urn", Opaque: "tier0:source-server"}},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		return nil, nil, err
	}
	return der, key, nil
}

func readServerIdentity(certPath, keyPath string) ([]byte, *rsa.PrivateKey, error) {
	certificatePEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	certificateBlock, _ := pem.Decode(certificatePEM)
	keyBlock, _ := pem.Decode(keyPEM)
	if certificateBlock == nil || keyBlock == nil {
		return nil, nil, errors.New("opcua: unreadable managed server identity")
	}
	parsed, err := x509.ParseCertificate(certificateBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	parsedKey, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, nil, err
	}
	key, ok := parsedKey.(*rsa.PrivateKey)
	if !ok {
		return nil, nil, errors.New("opcua: managed server key is not RSA")
	}
	return parsed.Raw, key, nil
}
