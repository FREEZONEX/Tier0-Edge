package opcuaruntime

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The certificate store reuses the on-disk layout node-opcua's
// OPCUACertificateManager wrote for every Source (runtime/source-opcua
// server.mjs): one directory per Source and pinned server certificate,
// holding own/certs, own/private, trusted, issuers and rejected folders.
// Devices already trust the identities living there, so an existing pair is
// always reused, never regenerated, and anything the Go runtime writes must
// stay readable by the Node runtime.

const (
	// applicationName matches server.mjs's OPCUAClient.create, which derives
	// the subject common name and the application URI from it.
	applicationName = "Tier0-Source"

	// keyBits is OPCUACertificateManager's default keySize.
	keyBits = 2048

	// validityDays is client_base_impl's validity: 365 * 10.
	validityDays = 365 * 10

	// systemTrustID names the store of a Source that pins no server
	// certificate, as server.mjs computes it.
	systemTrustID = "system"

	ownCertificateRelPath = "own/certs/client_certificate.pem"
	ownPrivateKeyRelPath  = "own/private/private_key.pem"
	opensslCnfRelPath     = "own/openssl.cnf"
)

// storeSubdirectories is the tree initialize() creates below every Source
// store, in node-opcua-pki's mkdir order.
var storeSubdirectories = []string{
	"own", "own/certs", "own/private",
	"rejected",
	"trusted", "trusted/certs", "trusted/crl",
	"issuers", "issuers/certs", "issuers/crl",
}

// identity is the application instance certificate one session presents.
type identity struct {
	Certificate    []byte // DER
	PrivateKey     *rsa.PrivateKey
	ApplicationURI string
	// TrustDirectory is the per-Source certificate store of this identity.
	TrustDirectory string
}

// store prepares client identities below root.
type store struct{ root string }

// errNoIdentity marks an empty own store, the only case where a new pair may
// be generated.
var errNoIdentity = errors.New("no own certificate yet")

// generateMu serializes identity generation. Without it, two concurrent first
// connections of one Source would each generate a pair and the store could end
// up presenting a certificate whose private key was overwritten.
var generateMu sync.Mutex

// trustID is the store suffix server.mjs derives from the pinned server
// certificate: the hex SHA-256 of its DER.
func trustID(pinned *x509.Certificate) string {
	if pinned == nil {
		return systemTrustID
	}
	sum := sha256.Sum256(pinned.Raw)
	return hex.EncodeToString(sum[:])
}

// sourceDirectory is the per-Source store node-opcua read and wrote for this
// Source and pinned server certificate.
func (s store) sourceDirectory(sourceID int64, pinned *x509.Certificate) string {
	return filepath.Join(s.root, fmt.Sprintf("source-%d-%s", sourceID, trustID(pinned)))
}

// clientIdentity prepares the identity of one client-role Source.
// pinned is the server certificate the Source explicitly trusts, or nil.
// values carries an optional user-supplied identity.
func (s store) clientIdentity(ctx context.Context, sourceID int64, pinned *x509.Certificate, values map[string]string) (*identity, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := s.sourceDirectory(sourceID, pinned)
	if id, ok, err := userIdentity(values); err != nil || ok {
		if err != nil {
			return nil, err
		}
		id.TrustDirectory = dir
		return id, nil
	}
	generateMu.Lock()
	defer generateMu.Unlock()
	id, err := loadOwnIdentity(dir)
	switch {
	case err == nil:
		return id, nil
	case !errors.Is(err, errNoIdentity):
		// A store that exists but cannot be used would be silently replaced by
		// generating over it. Devices already trust what is on disk, so fail
		// instead, like node-opcua's [NODE-OPCUA-E01] check does.
		return nil, failWith(codeCredentialInvalid, err)
	}
	return generateIdentity(dir)
}

// trustServer records the server certificate the Source explicitly trusts.
func (s store) trustServer(ctx context.Context, sourceID int64, pinned *x509.Certificate) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if pinned == nil {
		return nil
	}
	dest := filepath.Join(s.sourceDirectory(sourceID, pinned), "trusted", "certs", trustedCertificateFilename(pinned))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	want := encodeCertificatePEM(pinned.Raw)
	if existing, err := os.ReadFile(dest); err == nil && bytes.Equal(existing, want) {
		return nil
	}
	return writePublicFile(dest, want)
}

// userIdentity resolves the credential's user-supplied pair. The pair must be
// complete, RSA and carry exactly one SAN URI; it stays in memory only, like
// the temporary identity directory server.mjs deletes after connecting.
func userIdentity(values map[string]string) (*identity, bool, error) {
	certificatePem := values["clientCertificatePem"]
	privateKeyPem := values["clientPrivateKeyPem"]
	if certificatePem == "" && privateKeyPem == "" {
		return nil, false, nil
	}
	if certificatePem == "" || privateKeyPem == "" {
		return nil, false, fail(codeCredentialInvalid)
	}
	certificate, err := parseSingleCertificatePEM(certificatePem)
	if err != nil {
		return nil, false, failWith(codeCredentialInvalid, err)
	}
	key, err := parseRSAPrivateKeyPEM(privateKeyPem)
	if err != nil {
		return nil, false, failWith(codeCredentialInvalid, err)
	}
	if !samePublicPair(certificate, key) {
		return nil, false, failWith(codeCredentialInvalid, errors.New("certificate and private key do not match"))
	}
	uri, err := singleApplicationURI(certificate)
	if err != nil {
		return nil, false, failWith(codeCredentialInvalid, err)
	}
	return &identity{Certificate: certificate.Raw, PrivateKey: key, ApplicationURI: uri}, true, nil
}

// loadOwnIdentity reads back the identity node-opcua wrote. errNoIdentity
// reports an empty store; any other error is a store that must not be
// overwritten.
func loadOwnIdentity(dir string) (*identity, error) {
	certificatePath := filepath.Join(dir, ownCertificateRelPath)
	keyPath := filepath.Join(dir, ownPrivateKeyRelPath)
	certificatePresent := pathExists(certificatePath)
	keyPresent := pathExists(keyPath)
	switch {
	case !certificatePresent && !keyPresent:
		return nil, errNoIdentity
	case !certificatePresent || !keyPresent:
		return nil, fmt.Errorf("own store holds only one of certificate and private key")
	}
	certificate, err := readCertificateFile(certificatePath)
	if err != nil {
		return nil, err
	}
	key, err := readPrivateKeyFile(keyPath)
	if err != nil {
		return nil, err
	}
	if !samePublicPair(certificate, key) {
		return nil, errors.New("own certificate and private key do not match")
	}
	uri, err := singleApplicationURI(certificate)
	if err != nil {
		return nil, err
	}
	return &identity{Certificate: certificate.Raw, PrivateKey: key, ApplicationURI: uri, TrustDirectory: dir}, nil
}

// generateIdentity creates the pair node-opcua would have created on first
// connect: an RSA-2048 key, a ten year self-signed certificate, both stored
// under the names its client reads back.
func generateIdentity(dir string) (*identity, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	if err := createStoreSkeleton(dir); err != nil {
		return nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return nil, err
	}
	applicationURI := applicationURN(hostname)
	certificateDER, err := selfSignedCertificateDER(key, hostname, applicationURI)
	if err != nil {
		return nil, err
	}
	keyPEM, err := encodePrivateKeyPEM(key)
	if err != nil {
		return nil, err
	}
	if err := writePrivateFile(filepath.Join(dir, ownPrivateKeyRelPath), keyPEM); err != nil {
		return nil, err
	}
	if err := writePublicFile(filepath.Join(dir, ownCertificateRelPath), encodeCertificatePEM(certificateDER)); err != nil {
		return nil, err
	}
	return &identity{
		Certificate:    certificateDER,
		PrivateKey:     key,
		ApplicationURI: applicationURI,
		TrustDirectory: dir,
	}, nil
}

// createStoreSkeleton creates the tree and the openssl.cnf node-opcua's
// initialize() leaves behind, so the Node runtime reusing this store cannot
// tell the difference.
func createStoreSkeleton(dir string) error {
	for _, sub := range storeSubdirectories {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return err
		}
	}
	// initialize() repairs this directory to owner-only on every start.
	if err := os.Chmod(filepath.Join(dir, "own", "private"), 0o700); err != nil {
		return err
	}
	cnf := filepath.Join(dir, opensslCnfRelPath)
	if pathExists(cnf) {
		return nil
	}
	return writePublicFile(cnf, []byte(nodeOPCUAOpensslCnf))
}

// nsComment and the OID node-opcua-crypto stamps on every application
// certificate.
const (
	certificateComment = "Self-signed certificate generated by Node-OPCUA Certificate utility V2"
	oidNetscapeComment = "2.16.840.1.113730.1.13"
)

var (
	oidNetscapeCommentASN1 = asn1.ObjectIdentifier{2, 16, 840, 1, 113730, 1, 13}
	oidDomainComponent     = asn1.ObjectIdentifier{0, 9, 2342, 19200300, 100, 1, 25}
)

// selfSignedCertificateDER mirrors node-opcua-crypto's
// createSelfSignedCertificate for purpose ForApplication: SHA-256 RSA self
// signature, the key usage set its generator emits and the criticality bits
// its @peculiar/x509 generator chooses. The key usage and basic constraints
// extensions go through the template because crypto/x509 already marks them
// critical; the extended key usage and the Netscape comment go in as extra
// extensions because node-opcua marks the former critical and crypto/x509
// does not.
func selfSignedCertificateDER(key *rsa.PrivateKey, hostname, applicationURI string) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	uri, err := url.Parse(applicationURI)
	if err != nil {
		return nil, err
	}
	comment, err := asn1.Marshal(certificateComment)
	if err != nil {
		return nil, err
	}
	eku, err := asn1.Marshal([]asn1.ObjectIdentifier{
		{1, 3, 6, 1, 5, 5, 7, 3, 1}, // serverAuth
		{1, 3, 6, 1, 5, 5, 7, 3, 2}, // clientAuth
	})
	if err != nil {
		return nil, err
	}
	// Self-signed: crypto/x509 copies the AKI from the parent only when issuer
	// and subject differ, so the authority key id is set explicitly, the way
	// node-opcua's generator emits it.
	subjectKeyId := subjectKeyIdentifier(&key.PublicKey)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               certificateSubject(hostname),
		NotBefore:             now,
		NotAfter:              now.Add(time.Duration(validityDays) * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageKeyEncipherment | x509.KeyUsageDataEncipherment | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		DNSNames:              []string{hostname},
		URIs:                  []*url.URL{uri},
		SubjectKeyId:          subjectKeyId,
		AuthorityKeyId:        subjectKeyId,
		ExtraExtensions: []pkix.Extension{
			{Id: oidNetscapeCommentASN1, Value: comment},
			{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Critical: true, Value: eku},
		},
	}
	return x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
}

// certificateSubject mirrors node-opcua's makeSubject: CN=<name>@<host> of at
// most 63 characters, DC=<the rest of the host>, then the default subject
// suffix node-opcua ships.
func certificateSubject(hostname string) pkix.Name {
	commonName := applicationName + "@" + hostname
	if len(commonName) > 63 {
		commonName = commonName[:63]
	}
	name := pkix.Name{
		CommonName:   commonName,
		Organization: []string{"Sterfive"},
		Locality:     []string{"Orleans"},
		Country:      []string{"FR"},
	}
	if len(hostname) > 63 {
		name.ExtraNames = append(name.ExtraNames, pkix.AttributeTypeAndValue{Type: oidDomainComponent, Value: hostname[63:]})
	}
	return name
}

// applicationURN mirrors node-opcua's makeApplicationUrn(hostname, name):
// urn:<host>:<name>, with the host folded to a 16-hex MD5 prefix when the
// whole URN would exceed 64 characters.
func applicationURN(hostname string) string {
	host := hostname
	if len(host)+7+len(applicationName) >= 64 {
		sum := md5.Sum([]byte(host))
		host = hex.EncodeToString(sum[:])[:16]
	}
	return "urn:" + host + ":" + applicationName
}

// subjectKeyIdentifier is RFC 7093 method 1 over the PKCS#1 RSAPublicKey,
// the form @peculiar/x509 writes into node-opcua certificates.
func subjectKeyIdentifier(key *rsa.PublicKey) []byte {
	der, err := asn1.Marshal(rsaPublicKeyASN{N: key.N, E: key.E})
	if err != nil {
		return nil
	}
	sum := sha1.Sum(der)
	return sum[:]
}

// rsaPublicKeyASN is the PKCS#1 RSAPublicKey ASN.1 shape, used only to derive
// the subject key identifier.
type rsaPublicKeyASN struct {
	N *big.Int
	E int
}

// trustedCertificateFilename mirrors node-opcua's buildIdealCertificateName:
// <sanitized common name>[<hex SHA-1 thumbprint>].pem.
func trustedCertificateFilename(certificate *x509.Certificate) string {
	sum := sha1.Sum(certificate.Raw)
	return toFilenameLabel(certificate.Subject.CommonName) + "[" + hex.EncodeToString(sum[:]) + "].pem"
}

// toFilenameLabel mirrors node-opcua's toFilenameLabel: keep ASCII letters,
// digits and a few separators, replace everything else, cap at 64 characters
// and trim. NFKC folding (its first step) is not applied, so exotic common
// names sanitize to a shorter label than Node would choose; the thumbprint in
// brackets, not the label, identifies the file.
func toFilenameLabel(commonName string) string {
	var b strings.Builder
	for _, r := range commonName {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '.', r == '_', r == ' ', r == '-':
			b.WriteRune(r)
		case r >= 0x20 && r <= 0x7E:
			b.WriteRune('_')
		default:
			b.WriteRune('_')
		}
	}
	label := strings.TrimSpace(b.String())
	runes := []rune(label)
	if len(runes) > 64 {
		label = strings.TrimSpace(string(runes[:64]))
	}
	if label == "" {
		return "certificate"
	}
	return label
}

// samePublicPair reports whether the certificate carries the key's public
// half, the check node-opcua performs as [NODE-OPCUA-E01].
func samePublicPair(certificate *x509.Certificate, key *rsa.PrivateKey) bool {
	public, ok := certificate.PublicKey.(*rsa.PublicKey)
	return ok && public.N.Cmp(key.N) == 0 && public.E == key.E
}

// singleApplicationURI returns the certificate's only SAN URI, the value both
// server.mjs and the connection handshake require.
func singleApplicationURI(certificate *x509.Certificate) (string, error) {
	if len(certificate.URIs) != 1 || certificate.URIs[0] == nil || certificate.URIs[0].String() == "" {
		return "", fmt.Errorf("certificate carries %d SAN URIs", len(certificate.URIs))
	}
	return certificate.URIs[0].String(), nil
}

// parseSingleCertificatePEM decodes the first CERTIFICATE block of a PEM
// payload.
func parseSingleCertificatePEM(text string) (*x509.Certificate, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no CERTIFICATE pem block")
	}
	return x509.ParseCertificate(block.Bytes)
}

// parseRSAPrivateKeyPEM accepts the unencrypted PKCS#8 and PKCS#1 forms
// node-opcua reads; only RSA keys are usable as application identities.
func parseRSAPrivateKeyPEM(text string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("no private key pem block")
	}
	switch block.Type {
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("private key is not RSA")
		}
		return rsaKey, nil
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "ENCRYPTED PRIVATE KEY":
		return nil, errors.New("encrypted private key")
	default:
		return nil, fmt.Errorf("unexpected pem block %q", block.Type)
	}
}

func readCertificateFile(path string) (*x509.Certificate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s holds no CERTIFICATE pem block", path)
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return certificate, nil
}

func readPrivateKeyFile(path string) (*rsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := parseRSAPrivateKeyPEM(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return key, nil
}

func encodeCertificatePEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func encodePrivateKeyPEM(key *rsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// writePublicFile writes owner-writable, world-readable content: the mode
// node-opcua's fs.writeFile lands on under a standard umask.
func writePublicFile(path string, data []byte) error {
	return writeFileMode(path, data, 0o644)
}

// writePrivateFile writes owner-only content, the mode node-opcua enforces on
// private keys with restrictPrivateKeyFilePermissions.
func writePrivateFile(path string, data []byte) error {
	return writeFileMode(path, data, 0o600)
}

// writeFileMode writes through a temporary file and a rename so a concurrent
// reader and a crash mid-write can never expose a half-written PEM.
func writeFileMode(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = f.Close(); _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// nodeOPCUAOpensslCnf is the configuration file node-opcua-pki writes into
// own/openssl.cnf on first initialize; its content is a fixed template. It is
// reproduced verbatim so the Node runtime opening a store this code created
// keeps its file inventory identical.
const nodeOPCUAOpensslCnf = `##################################################################################################
## SIMPLE OPENSSL CONFIG FILE FOR SELF-SIGNED CERTIFICATE GENERATION
################################################################################################################

distinguished_name       = req_distinguished_name
default_md               = sha1

default_md                = sha256                      # The default digest algorithm

[ v3_ca ]
subjectKeyIdentifier        = hash
authorityKeyIdentifier      = keyid:always,issuer:always

# authorityKeyIdentifier    = keyid
basicConstraints            = CA:TRUE
keyUsage                    = critical, cRLSign, keyCertSign
nsComment                   = "Self-signed Certificate for CA generated by Node-OPCUA Certificate utility"
#nsCertType                 = sslCA, emailCA
#subjectAltName             = email:copy
#issuerAltName              = issuer:copy
#obj                        = DER:02:03
# crlDistributionPoints       = @crl_info
# [ crl_info ]
# URI.0                     = http://localhost:8900/crl.pem
subjectAltName              = $ENV::ALTNAME

[ req ]
days                      = 390
req_extensions            = v3_req
x509_extensions           = v3_ca

[v3_req]
basicConstraints       = CA:false
keyUsage               = critical, nonRepudiation, digitalSignature, keyEncipherment, dataEncipherment
subjectAltName         = $ENV::ALTNAME

[ v3_ca_signed]
subjectKeyIdentifier      = hash
authorityKeyIdentifier    = keyid,issuer
basicConstraints          = critical, CA:FALSE
keyUsage                  = nonRepudiation, digitalSignature, keyEncipherment, dataEncipherment
extendedKeyUsage          = clientAuth,serverAuth
nsComment                 = "certificate generated by Node-OPCUA Certificate utility and signed by a CA"
subjectAltName            = $ENV::ALTNAME
[ v3_selfsigned]
subjectKeyIdentifier      = hash
authorityKeyIdentifier    = keyid,issuer
basicConstraints          = critical, CA:FALSE
keyUsage                  = nonRepudiation, digitalSignature, keyEncipherment, dataEncipherment
extendedKeyUsage          = clientAuth,serverAuth
nsComment                 = "Self-signed certificate generated by Node-OPCUA Certificate utility"
subjectAltName            = $ENV::ALTNAME
[ req_distinguished_name ]
countryName             = Country Name (2 letter code)
countryName_default     = FR
countryName_min         = 2
countryName_max         = 2
# stateOrProvinceName     = State or Province Name (full name)
# stateOrProvinceName_default = Ile de France
# localityName            = Locality Name (city, district)
# localityName_default    = Paris
organizationName          = Organization Name (company)
organizationName_default  = NodeOPCUA
# organizationalUnitName  = Organizational Unit Name (department, division)
# organizationalUnitName_default = R&D
commonName                = Common Name (hostname, FQDN, IP, or your name)
commonName_max            = 256
commonName_default        = NodeOPCUA
# emailAddress            = Email Address
# emailAddress_max        = 40
# emailAddress_default    = node-opcua (at) node-opcua (dot) com
subjectAltName            = $ENV::ALTNAME`
