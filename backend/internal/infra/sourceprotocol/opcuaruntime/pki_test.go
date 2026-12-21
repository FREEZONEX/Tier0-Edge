package opcuaruntime

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"math/big"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// pkiNodeFixture is testdata/pki-node, a store the Node runtime wrote with
// OPCUACertificateManager.initialize, trustCertificate and the client's
// default certificate creation (the paths server.mjs exercises). Its lock
// files and the verification script are tooling, not store data.
const pkiNodeFixture = "testdata/pki-node"

func isNodeLockFile(rel string) bool {
	return rel == "mutex" || strings.HasSuffix(rel, ".mutex")
}

// copyFixture clones the Node store fixture into dest with its permission
// bits, skipping the Node verification script that lives alongside it.
func copyFixture(t *testing.T, dest string) {
	t.Helper()
	source := filepath.Join(pkiNodeFixture)
	require.NoError(t, filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dest, 0o755)
		}
		if strings.HasSuffix(rel, ".cjs") {
			return nil
		}
		target := filepath.Join(dest, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, info.Mode().Perm())
	}))
}

// treeOf maps every non-lock relative path below root to its permission bits.
func treeOf(t *testing.T, root string) map[string]fs.FileMode {
	t.Helper()
	tree := map[string]fs.FileMode{}
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." || isNodeLockFile(rel) || strings.Contains(rel, ".tmp-") || strings.HasSuffix(rel, ".cjs") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		tree[rel] = info.Mode().Perm()
		return nil
	}))
	return tree
}

func fixtureFile(t *testing.T, rel string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(pkiNodeFixture, rel))
	require.NoError(t, err)
	return raw
}

// Git omits empty directories and cannot record owner-only permission bits.
// Restore that part of the Node store contract independently of the generator.
func fixtureTree(t *testing.T) map[string]fs.FileMode {
	t.Helper()
	tree := treeOf(t, pkiNodeFixture)
	for _, dir := range []string{"issuers", "issuers/certs", "issuers/crl", "rejected", "trusted", "trusted/certs", "trusted/crl"} {
		tree[filepath.FromSlash(dir)] = 0o755
	}
	tree[filepath.FromSlash("own/private")] = 0o700
	tree[filepath.FromSlash("own/private/private_key.pem")] = 0o600
	return tree
}

func firstPEMType(t *testing.T, raw []byte) string {
	t.Helper()
	block, _ := pem.Decode(raw)
	require.NotNil(t, block, "no pem block")
	return block.Type
}

func fixtureOwnIdentity(t *testing.T) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	certBlock, _ := pem.Decode(fixtureFile(t, ownCertificateRelPath))
	require.NotNil(t, certBlock)
	certificate, err := x509.ParseCertificate(certBlock.Bytes)
	require.NoError(t, err)
	keyBlock, _ := pem.Decode(fixtureFile(t, ownPrivateKeyRelPath))
	require.NotNil(t, keyBlock)
	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	require.NoError(t, err)
	rsaKey, ok := key.(*rsa.PrivateKey)
	require.True(t, ok, "fixture private key is not RSA")
	return certificate, rsaKey
}

// selfSignedPair creates a throwaway application certificate and key with the
// given SAN URIs, in whatever PEM shapes the test asks for.
func selfSignedPair(t *testing.T, commonName string, uris []*url.URL) (*x509.Certificate, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true,
		URIs:                  uris,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	certificate, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return certificate, key
}

func mustParseURL(raw string) *url.URL {
	parsed, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return parsed
}

func encodePEM(t *testing.T, blockType string, der []byte) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}))
}

// TestClientIdentityReadsNodeStore pins the reuse path against the store the
// Node runtime wrote: same certificate DER, same private key, application URI
// taken from the certificate's SAN.
func TestClientIdentityReadsNodeStore(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "source-1-system")
	copyFixture(t, dir)

	id, err := (store{root: root}).clientIdentity(context.Background(), 1, nil, nil)
	require.NoError(t, err)
	require.Equal(t, dir, id.TrustDirectory)

	certificate, key := fixtureOwnIdentity(t)
	require.Equal(t, certificate.Raw, id.Certificate)
	require.Equal(t, key.N, id.PrivateKey.N)
	require.Equal(t, key.E, id.PrivateKey.E)
	require.Equal(t, certificate.URIs[0].String(), id.ApplicationURI)
}

// TestClientIdentityGeneratesNodeCompatibleStore creates the pair in an empty
// store and checks the on-disk result against the Node fixture: directory
// tree, file names, PEM types and permission bits.
func TestClientIdentityGeneratesNodeCompatibleStore(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	id, err := (store{root: root}).clientIdentity(ctx, 3, nil, nil)
	require.NoError(t, err)

	dir := filepath.Join(root, "source-3-"+systemTrustID)
	require.Equal(t, dir, id.TrustDirectory)

	// Tree, names and modes match the Node-written fixture.
	require.Equal(t, fixtureTree(t), treeOf(t, dir))
	require.Equal(t, fixtureFile(t, opensslCnfRelPath), fileBytes(t, filepath.Join(dir, opensslCnfRelPath)))

	// PEM types: certificate, and an unencrypted PKCS#8 private key.
	require.Equal(t, "CERTIFICATE", firstPEMType(t, fileBytes(t, filepath.Join(dir, ownCertificateRelPath))))
	require.Equal(t, "PRIVATE KEY", firstPEMType(t, fileBytes(t, filepath.Join(dir, ownPrivateKeyRelPath))))

	certificate, err := x509.ParseCertificate(id.Certificate)
	require.NoError(t, err)
	hostname, err := os.Hostname()
	require.NoError(t, err)

	// Servers configured to reject SHA-1 need a SHA-256 signature on the
	// application certificate, independent of the channel security policy.
	require.Equal(t, x509.SHA256WithRSA, certificate.SignatureAlgorithm)
	require.NoError(t, certificate.CheckSignature(certificate.SignatureAlgorithm, certificate.RawTBSCertificate, certificate.Signature))

	// Key: RSA-2048, pairing with the on-disk private key.
	public, ok := certificate.PublicKey.(*rsa.PublicKey)
	require.True(t, ok)
	require.Equal(t, 2048, public.N.BitLen())
	require.True(t, samePublicPair(certificate, id.PrivateKey))

	// Ten years (3650 fixed days, as node-opcua counts them), self-signed
	// (subject key id equals authority key id).
	require.Equal(t, certificate.NotBefore.Add(time.Duration(validityDays)*24*time.Hour).UTC(), certificate.NotAfter.UTC())
	require.NotEmpty(t, certificate.SubjectKeyId)
	require.Equal(t, certificate.SubjectKeyId, certificate.AuthorityKeyId)

	// Subject and SAN follow makeSubject / makeApplicationUrn.
	require.Equal(t, certificateSubject(hostname).CommonName, certificate.Subject.CommonName)
	require.Equal(t, []string{hostname}, certificate.DNSNames)
	require.Equal(t, applicationURN(hostname), certificate.URIs[0].String())
	require.Equal(t, applicationURN(hostname), id.ApplicationURI)

	// Extension set matches the node-opcua generator's inventory.
	extensions := map[string]bool{}
	for _, extension := range certificate.Extensions {
		extensions[extension.Id.String()] = true
	}
	require.Equal(t, map[string]bool{
		"2.16.840.1.113730.1.13": true, // Netscape comment
		"2.5.29.19":              true, // basic constraints
		"2.5.29.37":              true, // extended key usage
		"2.5.29.15":              true, // key usage
		"2.5.29.14":              true, // subject key identifier
		"2.5.29.35":              true, // authority key identifier
		"2.5.29.17":              true, // subject alternative name
	}, extensions)
	require.Contains(t, certificate.ExtKeyUsage, x509.ExtKeyUsageServerAuth)
	require.Contains(t, certificate.ExtKeyUsage, x509.ExtKeyUsageClientAuth)
	require.Equal(t, x509.KeyUsageDigitalSignature|x509.KeyUsageContentCommitment|x509.KeyUsageKeyEncipherment|x509.KeyUsageDataEncipherment|x509.KeyUsageCertSign, certificate.KeyUsage)

	// A second call reads back the same pair instead of regenerating.
	again, err := (store{root: root}).clientIdentity(ctx, 3, nil, nil)
	require.NoError(t, err)
	require.Equal(t, id.Certificate, again.Certificate)
	require.Equal(t, id.PrivateKey.N, again.PrivateKey.N)
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	return raw
}

// TestClientIdentityGenerationIsConcurrentSafe runs twenty first connections
// of one Source at once: exactly one pair ends up on disk and every caller
// receives the same certificate.
func TestClientIdentityGenerationIsConcurrentSafe(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := store{root: root}

	const racers = 20
	identities := make([]*identity, racers)
	failures := make([]error, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			identities[i], failures[i] = s.clientIdentity(ctx, 4, nil, nil)
		}(i)
	}
	wg.Wait()
	for i, err := range failures {
		require.NoError(t, err, "racer %d", i)
	}
	for i, id := range identities {
		require.Equal(t, identities[0].Certificate, id.Certificate, "racer %d", i)
	}

	dir := filepath.Join(root, "source-4-"+systemTrustID)
	certificates, err := filepath.Glob(filepath.Join(dir, "own", "certs", "*"))
	require.NoError(t, err)
	require.Len(t, certificates, 1)
	require.Equal(t, identities[0].Certificate, rawCertificateDER(t, certificates[0]))

	privateKeys, err := filepath.Glob(filepath.Join(dir, "own", "private", "*"))
	require.NoError(t, err)
	require.Len(t, privateKeys, 1)
	onDisk, err := readPrivateKeyFile(privateKeys[0])
	require.NoError(t, err)
	winner, err := x509.ParseCertificate(identities[0].Certificate)
	require.NoError(t, err)
	require.True(t, samePublicPair(winner, onDisk))
}

// rawCertificateDER decodes the first certificate of a PEM file.
func rawCertificateDER(t *testing.T, path string) []byte {
	t.Helper()
	block, _ := pem.Decode(fileBytes(t, path))
	require.NotNil(t, block)
	return block.Bytes
}

// TestClientIdentityRefusesBrokenStore covers the never-regenerate rule: a
// store holding an unusable or incomplete pair fails with credentialInvalid
// and leaves the certificate on disk untouched.
func TestClientIdentityRefusesBrokenStore(t *testing.T) {
	ctx := context.Background()

	build := func(t *testing.T) (string, string) {
		t.Helper()
		root := t.TempDir()
		dir := filepath.Join(root, "source-2-system")
		copyFixture(t, dir)
		return root, dir
	}
	expectRejection := func(t *testing.T, id *identity, err error, certPath string, before []byte) {
		t.Helper()
		require.Error(t, err)
		require.Nil(t, id)
		var failure *Error
		require.ErrorAs(t, err, &failure)
		require.Equal(t, codeCredentialInvalid, failure.Code)
		require.Equal(t, before, fileBytes(t, certPath))
	}

	t.Run("private key missing", func(t *testing.T) {
		root, dir := build(t)
		certPath := filepath.Join(dir, ownCertificateRelPath)
		before := fileBytes(t, certPath)
		require.NoError(t, os.Remove(filepath.Join(dir, ownPrivateKeyRelPath)))
		id, err := (store{root: root}).clientIdentity(ctx, 2, nil, nil)
		expectRejection(t, id, err, certPath, before)
	})

	t.Run("certificate missing", func(t *testing.T) {
		root, dir := build(t)
		keyPath := filepath.Join(dir, ownPrivateKeyRelPath)
		require.NoError(t, os.Remove(filepath.Join(dir, ownCertificateRelPath)))
		id, err := (store{root: root}).clientIdentity(ctx, 2, nil, nil)
		require.Error(t, err)
		require.Nil(t, id)
		// The private key must not have been replaced by a fresh pair.
		require.True(t, samePublicPair(fixtureOwnCertificateOnly(t), mustBePairable(t, fileBytes(t, keyPath))))
	})

	t.Run("certificate and key do not pair", func(t *testing.T) {
		root, dir := build(t)
		certPath := filepath.Join(dir, ownCertificateRelPath)
		before := fileBytes(t, certPath)
		_, other := selfSignedPair(t, "Other", []*url.URL{mustParseURL("urn:other:pair")})
		otherPEM, err := encodePrivateKeyPEM(other)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ownPrivateKeyRelPath), otherPEM, 0o600))
		id, err := (store{root: root}).clientIdentity(ctx, 2, nil, nil)
		expectRejection(t, id, err, certPath, before)
	})

	t.Run("certificate unreadable", func(t *testing.T) {
		root, dir := build(t)
		certPath := filepath.Join(dir, ownCertificateRelPath)
		require.NoError(t, os.WriteFile(certPath, []byte("not a pem file"), 0o644))
		// What must survive is the damaged content itself: nothing regenerates.
		before := []byte("not a pem file")
		id, err := (store{root: root}).clientIdentity(ctx, 2, nil, nil)
		expectRejection(t, id, err, certPath, before)
	})

	t.Run("certificate has no SAN URI", func(t *testing.T) {
		root, dir := build(t)
		certPath := filepath.Join(dir, ownCertificateRelPath)
		certificate, key := selfSignedPair(t, "Tier0-Source", nil)
		replacement := []byte(encodePEM(t, "CERTIFICATE", certificate.Raw))
		require.NoError(t, os.WriteFile(certPath, replacement, 0o644))
		keyPEM, err := encodePrivateKeyPEM(key)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, ownPrivateKeyRelPath), keyPEM, 0o600))
		// What must survive is the SAN-less certificate: nothing regenerates.
		id, err := (store{root: root}).clientIdentity(ctx, 2, nil, nil)
		expectRejection(t, id, err, certPath, replacement)
	})
}

func fixtureOwnCertificateOnly(t *testing.T) *x509.Certificate {
	t.Helper()
	certificate, _ := fixtureOwnIdentity(t)
	return certificate
}

func mustBePairable(t *testing.T, raw []byte) *rsa.PrivateKey {
	t.Helper()
	key, err := parseRSAPrivateKeyPEM(string(raw))
	require.NoError(t, err)
	return key
}

// TestClientIdentityUserSupplied keeps the user's pair in memory: nothing is
// written below the store root, and every malformed variant is rejected with
// credentialInvalid.
func TestClientIdentityUserSupplied(t *testing.T) {
	ctx := context.Background()

	goodCertificate, goodKey := selfSignedPair(t, "Supplied", []*url.URL{mustParseURL("urn:test:supplied")})
	goodCertPEM := encodePEM(t, "CERTIFICATE", goodCertificate.Raw)
	goodKeyPEM, err := encodePrivateKeyPEM(goodKey)
	require.NoError(t, err)
	goodKeyPKCS1PEM := encodePEM(t, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(goodKey))

	expectInvalid := func(t *testing.T, values map[string]string) {
		t.Helper()
		root := t.TempDir()
		id, err := (store{root: root}).clientIdentity(ctx, 9, nil, values)
		require.Error(t, err)
		require.Nil(t, id)
		var failure *Error
		require.ErrorAs(t, err, &failure)
		require.Equal(t, codeCredentialInvalid, failure.Code)
		require.Empty(t, treeOf(t, root))
	}

	t.Run("valid pair stays in memory", func(t *testing.T) {
		root := t.TempDir()
		id, err := (store{root: root}).clientIdentity(ctx, 9, nil, map[string]string{
			"clientCertificatePem": goodCertPEM,
			"clientPrivateKeyPem":  string(goodKeyPEM),
		})
		require.NoError(t, err)
		require.Equal(t, goodCertificate.Raw, id.Certificate)
		require.Equal(t, goodKey.N, id.PrivateKey.N)
		require.Equal(t, goodCertificate.URIs[0].String(), id.ApplicationURI)
		require.Equal(t, filepath.Join(root, "source-9-system"), id.TrustDirectory)
		require.Empty(t, treeOf(t, root))
	})

	t.Run("pkcs1 key accepted", func(t *testing.T) {
		root := t.TempDir()
		id, err := (store{root: root}).clientIdentity(ctx, 9, nil, map[string]string{
			"clientCertificatePem": goodCertPEM,
			"clientPrivateKeyPem":  goodKeyPKCS1PEM,
		})
		require.NoError(t, err)
		require.Equal(t, goodKey.N, id.PrivateKey.N)
		require.Empty(t, treeOf(t, root))
	})

	t.Run("certificate without key", func(t *testing.T) {
		expectInvalid(t, map[string]string{"clientCertificatePem": goodCertPEM})
	})
	t.Run("key without certificate", func(t *testing.T) {
		expectInvalid(t, map[string]string{"clientPrivateKeyPem": string(goodKeyPEM)})
	})
	t.Run("pair does not match", func(t *testing.T) {
		_, otherKey := selfSignedPair(t, "Other", []*url.URL{mustParseURL("urn:test:other")})
		otherPEM, err := encodePrivateKeyPEM(otherKey)
		require.NoError(t, err)
		expectInvalid(t, map[string]string{
			"clientCertificatePem": goodCertPEM,
			"clientPrivateKeyPem":  string(otherPEM),
		})
	})
	t.Run("non-RSA private key", func(t *testing.T) {
		ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		ecDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
		require.NoError(t, err)
		ecCertificate, _ := selfSignedPair(t, "EC", []*url.URL{mustParseURL("urn:test:ec")})
		expectInvalid(t, map[string]string{
			"clientCertificatePem": encodePEM(t, "CERTIFICATE", ecCertificate.Raw),
			"clientPrivateKeyPem":  encodePEM(t, "PRIVATE KEY", ecDER),
		})
	})
	t.Run("no SAN URI", func(t *testing.T) {
		certificate, key := selfSignedPair(t, "NoURI", nil)
		keyPEM, err := encodePrivateKeyPEM(key)
		require.NoError(t, err)
		expectInvalid(t, map[string]string{
			"clientCertificatePem": encodePEM(t, "CERTIFICATE", certificate.Raw),
			"clientPrivateKeyPem":  string(keyPEM),
		})
	})
	t.Run("two SAN URIs", func(t *testing.T) {
		certificate, key := selfSignedPair(t, "TwoURIs", []*url.URL{
			mustParseURL("urn:test:first"),
			mustParseURL("urn:test:second"),
		})
		keyPEM, err := encodePrivateKeyPEM(key)
		require.NoError(t, err)
		expectInvalid(t, map[string]string{
			"clientCertificatePem": encodePEM(t, "CERTIFICATE", certificate.Raw),
			"clientPrivateKeyPem":  string(keyPEM),
		})
	})
	t.Run("encrypted private key", func(t *testing.T) {
		expectInvalid(t, map[string]string{
			"clientCertificatePem": goodCertPEM,
			"clientPrivateKeyPem":  "-----BEGIN ENCRYPTED PRIVATE KEY-----\nZm9v\n-----END ENCRYPTED PRIVATE KEY-----\n",
		})
	})
}

// TestTrustServerMatchesNodeLayout checks the pinned server certificate lands
// where trustCertificate puts it: trusted/certs/<label>[<sha1>].pem inside the
// Source's store, one CERTIFICATE PEM at mode 0644, idempotent on rewrite.
func TestTrustServerMatchesNodeLayout(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := store{root: root}

	pinned, _ := selfSignedPair(t, "DeviceServer", []*url.URL{mustParseURL("urn:device:server")})
	require.NoError(t, s.trustServer(ctx, 7, pinned))

	sum := sha1.Sum(pinned.Raw)
	name := "DeviceServer[" + hex.EncodeToString(sum[:]) + "].pem"
	dir := filepath.Join(root, "source-7-"+trustID(pinned))
	path := filepath.Join(dir, "trusted", "certs", name)
	require.FileExists(t, path)

	block, _ := pem.Decode(fileBytes(t, path))
	require.NotNil(t, block)
	require.Equal(t, "CERTIFICATE", block.Type)
	require.Equal(t, pinned.Raw, block.Bytes)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o644), info.Mode().Perm())

	// Rewriting after damage restores the certificate bytes.
	require.NoError(t, os.WriteFile(path, []byte("damaged"), 0o644))
	require.NoError(t, s.trustServer(ctx, 7, pinned))
	require.Equal(t, encodeCertificatePEM(pinned.Raw), fileBytes(t, path))

	// The Node fixture recorded DeviceServer[6f4d04369b429b3a0d280cd38857dd3bf86cd255].pem
	// for a CN=DeviceServer server certificate: same label, same thumbprint form.
	// Sanitizing keeps ASCII letters, digits, space, dot, underscore and dash.
	require.Equal(t, "Device_ Server", toFilenameLabel("Device: Server"))
	require.Equal(t, "Tier0-Source_yanglei-dev-204", toFilenameLabel("Tier0-Source@yanglei-dev-204"))
	require.Equal(t, "certificate", toFilenameLabel(""))
}

// TestNodeRuntimeReadsGoStore runs the Node runtime against a store the Go
// runtime created: initialize() plus the client's default certificate check
// must keep the Go-written certificate and read the pinned server certificate
// back. It is opt-in because it spawns an external Node process next to the
// package's parallel tests: set TIER0_NODE_OPCUA_MODULES to the node_modules
// directory holding node-opcua to run it.
func TestNodeRuntimeReadsGoStore(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not installed: %v", err)
	}
	modules := os.Getenv("TIER0_NODE_OPCUA_MODULES")
	if modules == "" {
		t.Skip("set TIER0_NODE_OPCUA_MODULES to the directory holding node-opcua to run this parity check")
	}
	if _, err := os.Stat(filepath.Join(modules, "node-opcua")); err != nil {
		t.Skipf("node-opcua modules not present at %s: %v", modules, err)
	}

	ctx := context.Background()
	root := t.TempDir()
	s := store{root: root}

	// One Source, one pinned server certificate: identity and trust land in
	// the same per-Source store, as server.mjs's connectSession sets it up.
	pinned, _ := selfSignedPair(t, "DeviceServer", []*url.URL{mustParseURL("urn:device:server")})
	id, err := s.clientIdentity(ctx, 5, pinned, nil)
	require.NoError(t, err)
	require.NoError(t, s.trustServer(ctx, 5, pinned))

	script := filepath.Join(pkiNodeFixture, "verify-go-store.cjs")
	command := exec.Command(nodeBin, script, id.TrustDirectory)
	command.Env = append(os.Environ(), "NODE_PATH="+modules)
	out, err := command.CombinedOutput()
	require.NoError(t, err, "node verification failed: %s", out)

	var report struct {
		Serial       string  `json:"serial"`
		KeyType      string  `json:"keyType"`
		SanURI       *string `json:"sanUri"`
		TrustedCerts int     `json:"trustedCerts"`
	}
	require.NoError(t, json.Unmarshal(out, &report))

	certificate, err := x509.ParseCertificate(id.Certificate)
	require.NoError(t, err)
	require.Equal(t, strings.ToUpper(fmt.Sprintf("%x", certificate.SerialNumber)), report.Serial)
	require.Equal(t, "-----BEGIN PRIVATE KEY-----", report.KeyType)
	require.NotNil(t, report.SanURI)
	require.Equal(t, id.ApplicationURI, *report.SanURI)
	require.Equal(t, 1, report.TrustedCerts)
}
