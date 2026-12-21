package opcuaruntime

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/binary"
	"net/url"
	"testing"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uacp"
	"github.com/gopcua/opcua/uapolicy"
	"github.com/gopcua/opcua/uasc"
	"github.com/stretchr/testify/require"

	"backend/internal/domain/sourcestream"
)

// managedFixture builds a Server-role Source declaration.
func managedFixture(sourceID int64, ref string, username, secret string) sourcestream.ManagedServerSource {
	return sourcestream.ManagedServerSource{
		SourceID: sourceID,
		Definition: sourcestream.SourceDefinition{
			Name: "source", Protocol: sourcestream.OPCUA, Endpoint: "opc.tcp://managed",
			Role: sourcestream.ServerRole, RuntimeLocation: "local", CredentialRef: ref,
			OPCUA: &sourcestream.OPCUAOptions{
				SecurityMode: "None", SecurityPolicy: "None",
				ServerNodes: []sourcestream.OPCUAServerNode{},
			},
		},
		Credential: sourcestream.Credential{Kind: "basic", Username: username, Secret: secret},
	}
}

// managedBody wraps a Source as a request for the adapter contract.
func managedBody(source sourcestream.ManagedServerSource) Request {
	return Request{SourceID: source.SourceID, Definition: source.Definition, Credential: source.Credential}
}

func TestValidateManagedDeclaration(t *testing.T) {
	base := managedFixture(1, "cred-1", "user", "pass")
	base.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "temperature", Name: "Temperature", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
		{ID: "reset", Name: "Reset", NodeClass: "Method", DataType: "String", Direction: "ingress"},
	}
	require.NoError(t, validateManaged(managedBody(base)))

	// A client-role Source is not a managed server.
	client := base
	client.Definition.Role = sourcestream.ClientRole
	require.Error(t, validateManaged(managedBody(client)))

	// The endpoint must be the managed marker.
	wrongEndpoint := base
	wrongEndpoint.Definition.Endpoint = "opc.tcp://10.0.0.1:4840"
	require.Error(t, validateManaged(managedBody(wrongEndpoint)))

	// A managed Source requires a basic credential.
	anonymous := base
	anonymous.Credential = sourcestream.Credential{Kind: "custom"}
	require.Error(t, validateManaged(managedBody(anonymous)))

	// Security mode and policy must pair, and encryption is limited to the one
	// policy the runtime implements.
	badPolicy := base
	badPolicy.Definition.OPCUA = &sourcestream.OPCUAOptions{SecurityMode: "SignAndEncrypt", SecurityPolicy: "Basic256"}
	badPolicy.Definition.OPCUA.ServerNodes = base.Definition.OPCUA.ServerNodes
	require.Error(t, validateManaged(managedBody(badPolicy)))

	// A declared node set is required.
	empty := base
	empty.Definition.OPCUA = &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None"}
	require.Error(t, validateManaged(managedBody(empty)))

	// Undeclared resource references are out of scope.
	undeclared := base
	undeclared.Definition.OPCUA.NodeIDs = []string{"absent"}
	require.Error(t, validateManaged(managedBody(undeclared)))

	// A method must be ingress and carry a String payload.
	badMethod := base
	badMethod.Definition.OPCUA = &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", ServerNodes: []sourcestream.OPCUAServerNode{
		{ID: "m", Name: "M", NodeClass: "Method", DataType: "Double", Direction: "ingress"},
	}}
	require.Error(t, validateManaged(managedBody(badMethod)))

	// An unsupported data type fails.
	badType := base
	badType.Definition.OPCUA = &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", ServerNodes: []sourcestream.OPCUAServerNode{
		{ID: "v", Name: "V", NodeClass: "Variable", DataType: "UInt64", Direction: "ingress"},
	}}
	require.Error(t, validateManaged(managedBody(badType)))
}

func TestManagedSignatureTracksContent(t *testing.T) {
	first := managedFixture(1, "cred-1", "user", "pass")
	first.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "a", Name: "A", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"}}
	second := first
	require.Equal(t, managedSignature(first), managedSignature(second))

	// A rotated secret invalidates the signature and rebuilds the Source.
	second.Credential.Secret = "rotated"
	require.NotEqual(t, managedSignature(first), managedSignature(second))

	// A changed node set does too.
	third := first
	nodes := append([]sourcestream.OPCUAServerNode(nil), first.Definition.OPCUA.ServerNodes...)
	nodes[0].Direction = "ingress"
	third.Definition.OPCUA = &sourcestream.OPCUAOptions{SecurityMode: "None", SecurityPolicy: "None", ServerNodes: nodes}
	require.NotEqual(t, managedSignature(first), managedSignature(third))
}

// startManaged builds and starts a server on a free port.
func startManaged(t *testing.T) *managedServer {
	t.Helper()
	role, err := NewManagedServer(Config{PKIRoot: t.TempDir(), ManagedPort: freePort(t), ManagedHostname: "127.0.0.1"})
	require.NoError(t, err)
	server := role.(*managedServer)
	t.Cleanup(func() { _ = server.Close() })
	require.NoError(t, server.EnsureStarted(context.Background()))
	return server
}

// activation builds an ActivateSession request with a plain user token.
func activation(user, secret string) *ua.ActivateSessionRequest {
	password := make([]byte, 4+len(secret))
	password[0] = byte(len(secret))
	copy(password[4:], secret)
	return &ua.ActivateSessionRequest{
		RequestHeader: &ua.RequestHeader{AuthenticationToken: ua.NewNumericNodeID(0, 42)},
		UserIdentityToken: &ua.ExtensionObject{Value: &ua.UserNameIdentityToken{
			UserName: user, Password: password, PolicyID: "anonymous",
		}},
	}
}

func TestManagedAuthentication(t *testing.T) {
	server := startManaged(t)
	source := managedFixture(1, "cred-1", "user", "pass")
	source.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "temperature", Name: "Temperature", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"}}
	_, err := server.Sync(context.Background(), []sourcestream.ManagedServerSource{source})
	require.NoError(t, err)

	// The declared account authenticates.
	response, err := server.activateSession(nil, activation("source:1:cred-1:user", "pass"), 1)
	require.NoError(t, err)
	require.Equal(t, ua.StatusOK, response.(*ua.ActivateSessionResponse).ResponseHeader.ServiceResult)
	require.Equal(t, int64(1), server.identities[ua.NewNumericNodeID(0, 42).String()])

	// A wrong password, an unknown user and an anonymous token are refused.
	for _, request := range []*ua.ActivateSessionRequest{
		activation("source:1:cred-1:user", "wrong"),
		activation("source:1:cred-1:absent", "pass"),
		{RequestHeader: &ua.RequestHeader{AuthenticationToken: ua.NewNumericNodeID(0, 7)}},
	} {
		response, err := server.activateSession(nil, request, 1)
		require.NoError(t, err)
		require.Equal(t, ua.StatusBadUserAccessDenied, response.(*ua.ActivateSessionResponse).ResponseHeader.ServiceResult)
	}
}

func TestManagedAuthorizationIsPerSource(t *testing.T) {
	server := startManaged(t)
	first := managedFixture(1, "cred-1", "user", "pass")
	first.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "a", Name: "A", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"}}
	second := managedFixture(2, "cred-2", "user2", "pass2")
	second.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "b", Name: "B", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"}}
	_, err := server.Sync(context.Background(), []sourcestream.ManagedServerSource{first, second})
	require.NoError(t, err)

	require.Equal(t, int64(1), server.sources[1].sourceID)
	require.NotNil(t, server.sources[1].points["a"])
	require.NotNil(t, server.sources[2].points["b"])

	// Authenticate for Source 1 and read Source 1's node: allowed.
	token := ua.NewNumericNodeID(0, 100)
	server.identities[token.String()] = 1
	response, err := server.read(nil, &ua.ReadRequest{
		RequestHeader: &ua.RequestHeader{AuthenticationToken: token},
		NodesToRead:   []*ua.ReadValueID{{NodeID: server.sources[1].points["a"].nodeID, AttributeID: ua.AttributeIDValue}},
	}, 1)
	require.NoError(t, err)
	firstResult := response.(*ua.ReadResponse).Results[0]
	require.NotEqual(t, ua.StatusBadUserAccessDenied, firstResult.Status)

	// The same identity must not reach Source 2's node.
	response, err = server.read(nil, &ua.ReadRequest{
		RequestHeader: &ua.RequestHeader{AuthenticationToken: token},
		NodesToRead:   []*ua.ReadValueID{{NodeID: server.sources[2].points["b"].nodeID, AttributeID: ua.AttributeIDValue}},
	}, 2)
	require.NoError(t, err)
	require.Equal(t, ua.StatusBadUserAccessDenied, response.(*ua.ReadResponse).Results[0].Status)

	// An unauthenticated request is refused everywhere.
	response, err = server.read(nil, &ua.ReadRequest{
		RequestHeader: &ua.RequestHeader{AuthenticationToken: ua.NewNumericNodeID(0, 999)},
		NodesToRead:   []*ua.ReadValueID{{NodeID: server.sources[1].points["a"].nodeID, AttributeID: ua.AttributeIDValue}},
	}, 3)
	require.NoError(t, err)
	require.Equal(t, ua.StatusBadUserAccessDenied, response.(*ua.ReadResponse).Results[0].Status)
}

func TestManagedSyncRenewsAndWithdraws(t *testing.T) {
	server := startManaged(t)
	source := managedFixture(1, "cred-1", "user", "pass")
	source.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "a", Name: "A", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"}}
	_, err := server.Sync(context.Background(), []sourcestream.ManagedServerSource{source})
	require.NoError(t, err)
	require.Len(t, server.sources, 1)
	nodeID := server.sources[1].points["a"].nodeID

	// Renewal keeps the same subtree and its identity.
	server.identities["kept"] = 1
	_, err = server.Sync(context.Background(), []sourcestream.ManagedServerSource{source})
	require.NoError(t, err)
	require.Equal(t, nodeID.String(), server.sources[1].points["a"].nodeID.String())
	require.Contains(t, server.identities, "kept")

	// An empty snapshot withdraws every Source and its identities.
	_, err = server.Sync(context.Background(), []sourcestream.ManagedServerSource{})
	require.NoError(t, err)
	require.Empty(t, server.sources)
	require.NotContains(t, server.identities, "kept")
	require.Nil(t, server.namespace.Node(nodeID))
}

func TestManagedInvokeReadsAndWritesDeclaredNodes(t *testing.T) {
	server := startManaged(t)
	source := managedFixture(1, "cred-1", "user", "pass")
	source.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "setpoint", Name: "Setpoint", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
		{ID: "ingress", Name: "Ingress", NodeClass: "Variable", DataType: "Double", Direction: "ingress"},
	}
	_, err := server.Sync(context.Background(), []sourcestream.ManagedServerSource{source})
	require.NoError(t, err)

	body := managedBody(source)
	body.ResourceRef = "opcua:setpoint"
	// No value yet: a read reports a missing sample rather than a fake zero.
	_, err = server.Invoke(body)
	require.Error(t, err)

	updated, err := server.Invoke(Request{
		SourceID: body.SourceID, Definition: body.Definition, Credential: body.Credential,
		ResourceRef: "opcua:setpoint", Input: map[string]any{"operation": "write", "value": float64(12.5)},
	})
	require.NoError(t, err)
	require.Contains(t, string(updated), "server-value-updated")

	read, err := server.Invoke(body)
	require.NoError(t, err)
	require.Contains(t, string(read), "12.5")

	// An ingress node is written by devices, not by the platform.
	_, err = server.Invoke(Request{
		SourceID: body.SourceID, Definition: body.Definition, Credential: body.Credential,
		ResourceRef: "opcua:ingress", Input: map[string]any{"operation": "write", "value": float64(1)},
	})
	require.Error(t, err)
}

func TestManagedLeaseExpiryWithdrawsSource(t *testing.T) {
	role, err := NewManagedServer(Config{PKIRoot: t.TempDir(), ManagedPort: freePort(t), ManagedHostname: "127.0.0.1", ManagedLease: 50 * time.Millisecond})
	require.NoError(t, err)
	server := role.(*managedServer)
	t.Cleanup(func() { _ = server.Close() })
	require.NoError(t, server.EnsureStarted(context.Background()))
	source := managedFixture(1, "cred-1", "user", "pass")
	source.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{{ID: "a", Name: "A", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"}}
	_, err = server.Sync(context.Background(), []sourcestream.ManagedServerSource{source})
	require.NoError(t, err)
	require.Len(t, server.sources, 1)

	require.Eventually(t, func() bool {
		server.mu.Lock()
		defer server.mu.Unlock()
		return len(server.sources) == 0
	}, 3*time.Second, 25*time.Millisecond)
}

// A standard client encrypts [total length][password][server nonce]; the nonce
// must be split off and checked, not compared as part of the password.
func TestManagedPasswordTokenStripsSessionNonce(t *testing.T) {
	server := startManaged(t)
	nonce := make([]byte, 32)
	_, err := rand.Read(nonce)
	require.NoError(t, err)
	const secret = "device-pass-1"
	blob := make([]byte, 4+len(secret)+len(nonce))
	binary.LittleEndian.PutUint32(blob, uint32(len(secret)+len(nonce)))
	copy(blob[4:], secret)
	copy(blob[4+len(secret):], nonce)
	encrypted, err := rsa.EncryptPKCS1v15(rand.Reader, &server.privateKey.PublicKey, blob)
	require.NoError(t, err)
	token := &ua.UserNameIdentityToken{
		Password: encrypted, EncryptionAlgorithm: "http://www.w3.org/2001/04/xmlenc#rsa-1_5",
	}
	password, err := server.decryptPassword(token, nonce)
	require.NoError(t, err)
	require.Equal(t, secret, password)

	// A nonce that does not match the encrypted tail is refused.
	_, err = server.decryptPassword(token, make([]byte, len(nonce)))
	require.Error(t, err)

	// Spoofing an RSA algorithm URI with plaintext bytes must never bypass RSA decryption.
	spoofed := &ua.UserNameIdentityToken{
		Password: []byte(secret), EncryptionAlgorithm: "http://www.w3.org/2001/04/xmlenc#rsa-oaep",
	}
	_, err = server.decryptPassword(spoofed, nonce)
	require.Error(t, err)
}

func openTestSecureChannel(t *testing.T, ctx context.Context, endpoint string, cfg *uasc.Config) *uasc.SecureChannel {
	t.Helper()
	conn, err := uacp.Dial(ctx, endpoint)
	require.NoError(t, err)
	errCh := make(chan error, 8)
	sc, err := uasc.NewSecureChannel(endpoint, conn, cfg, errCh)
	require.NoError(t, err)
	require.NoError(t, sc.Open(ctx))
	t.Cleanup(func() {
		_ = sc.Close()
		_ = conn.Close()
	})
	return sc
}

func noneChannelConfig() *uasc.Config {
	return &uasc.Config{
		SecurityPolicyURI: ua.SecurityPolicyURINone,
		SecurityMode:      ua.MessageSecurityModeNone,
		Lifetime:          60_000,
		RequestTimeout:    5 * time.Second,
	}
}

func secureChannelConfig(t *testing.T, serverCertDER []byte) (*uasc.Config, []byte, *rsa.PrivateKey) {
	t.Helper()
	clientCert, clientKey := selfSignedPair(t, "ManagedTestClient", []*url.URL{{Scheme: "urn", Opaque: "tier0:test:managed-client"}})
	return &uasc.Config{
		SecurityPolicyURI: ua.SecurityPolicyURIBasic256Sha256,
		SecurityMode:      ua.MessageSecurityModeSignAndEncrypt,
		Certificate:       clientCert.Raw,
		LocalKey:          clientKey,
		RemoteCertificate: serverCertDER,
		Thumbprint:        uapolicy.Thumbprint(serverCertDER),
		Lifetime:          60_000,
		RequestTimeout:    5 * time.Second,
	}, clientCert.Raw, clientKey
}

func TestManagedSecurityPolicyDowngradeRejected(t *testing.T) {
	srv := startManaged(t)
	source := managedFixture(1, "cred-sec", "device", "super-secret-pass")
	source.Definition.OPCUA.SecurityMode = "SignAndEncrypt"
	source.Definition.OPCUA.SecurityPolicy = "Basic256Sha256"
	source.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "temperature", Name: "Temperature", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
	}
	_, err := srv.Sync(context.Background(), []sourcestream.ManagedServerSource{source})
	require.NoError(t, err)
	username := srv.sources[1].username
	nodeID := srv.sources[1].points["temperature"].nodeID

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Downgrade attempt: connect over None/None channel with the real username
	// & RSA-encrypted password -> ActivateSession itself must be rejected.
	downgradeSC := openTestSecureChannel(t, ctx, srv.endpointURL(), noneChannelConfig())
	var downCreateResp *ua.CreateSessionResponse
	require.NoError(t, downgradeSC.SendRequest(ctx, &ua.CreateSessionRequest{
		ClientDescription:       &ua.ApplicationDescription{ApplicationURI: "urn:tier0:test:downgrade"},
		EndpointURL:             srv.endpointURL(),
		SessionName:             "downgrade-attempt",
		RequestedSessionTimeout: 60_000,
	}, nil, func(v ua.Response) error {
		downCreateResp = v.(*ua.CreateSessionResponse)
		return nil
	}))
	downEncPass, downEncAlg, err := downgradeSC.EncryptUserPassword(ua.SecurityPolicyURIBasic256Sha256, source.Credential.Secret, downCreateResp.ServerCertificate, downCreateResp.ServerNonce)
	require.NoError(t, err)
	err = downgradeSC.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID:            "username_basic256sha256",
			UserName:            username,
			Password:            downEncPass,
			EncryptionAlgorithm: downEncAlg,
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, downCreateResp.AuthenticationToken, func(ua.Response) error { return nil })
	require.ErrorIs(t, err, ua.StatusBadUserAccessDenied, "Basic256Sha256 Source must refuse None/None channel downgrade")
	srv.mu.Lock()
	_, downRegistered := srv.identities[downCreateResp.AuthenticationToken.String()]
	srv.mu.Unlock()
	require.False(t, downRegistered)

	// 2. Secured channel with plaintext (non-RSA) password token -> must be rejected.
	secCfg, clientCertDER, _ := secureChannelConfig(t, srv.certificate)
	rawSec := openTestSecureChannel(t, ctx, srv.endpointURL(), secCfg)
	clientNonce := make([]byte, 32)
	_, err = rand.Read(clientNonce)
	require.NoError(t, err)
	var createResp *ua.CreateSessionResponse
	require.NoError(t, rawSec.SendRequest(ctx, &ua.CreateSessionRequest{
		ClientDescription:       &ua.ApplicationDescription{ApplicationURI: "urn:tier0:test:managed-client"},
		EndpointURL:             srv.endpointURL(),
		SessionName:             "plaintext-password-attempt",
		ClientNonce:             clientNonce,
		ClientCertificate:       clientCertDER,
		RequestedSessionTimeout: 60_000,
	}, nil, func(v ua.Response) error {
		createResp = v.(*ua.CreateSessionResponse)
		return nil
	}))
	sig, sigAlg, err := rawSec.NewSessionSignature(createResp.ServerCertificate, createResp.ServerNonce)
	require.NoError(t, err)
	plainBlob := make([]byte, 4+len(source.Credential.Secret)+len(createResp.ServerNonce))
	binary.LittleEndian.PutUint32(plainBlob, uint32(len(source.Credential.Secret)+len(createResp.ServerNonce)))
	copy(plainBlob[4:], source.Credential.Secret)
	copy(plainBlob[4+len(source.Credential.Secret):], createResp.ServerNonce)
	err = rawSec.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{Algorithm: sigAlg, Signature: sig},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID:            "username",
			UserName:            username,
			Password:            plainBlob,
			EncryptionAlgorithm: "",
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, createResp.AuthenticationToken, func(ua.Response) error { return nil })
	require.ErrorIs(t, err, ua.StatusBadUserAccessDenied, "Basic256Sha256 Source must reject plaintext password token")

	// 3. Proper Basic256Sha256/SignAndEncrypt channel with RSA-encrypted password
	// and valid client signature succeeds and can write/read its own node.
	goodEncPass, goodEncAlg, err := rawSec.EncryptUserPassword(ua.SecurityPolicyURIBasic256Sha256, source.Credential.Secret, createResp.ServerCertificate, createResp.ServerNonce)
	require.NoError(t, err)
	require.NoError(t, rawSec.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{Algorithm: sigAlg, Signature: sig},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID:            "username_basic256sha256",
			UserName:            username,
			Password:            goodEncPass,
			EncryptionAlgorithm: goodEncAlg,
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, createResp.AuthenticationToken, func(ua.Response) error { return nil }))

	val, err := ua.NewVariant(float64(21.5))
	require.NoError(t, err)
	var writeResp *ua.WriteResponse
	require.NoError(t, rawSec.SendRequest(ctx, &ua.WriteRequest{
		NodesToWrite: []*ua.WriteValue{{
			NodeID:      nodeID,
			AttributeID: ua.AttributeIDValue,
			Value:       &ua.DataValue{EncodingMask: ua.DataValueValue, Value: val},
		}},
	}, createResp.AuthenticationToken, func(v ua.Response) error {
		writeResp = v.(*ua.WriteResponse)
		return nil
	}))
	require.Equal(t, ua.StatusOK, writeResp.Results[0])
}

func TestManagedBrowseNextAuthAndRejection(t *testing.T) {
	srv := startManaged(t)
	first := managedFixture(1, "cred-1", "u1", "p1")
	first.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "secret", Name: "Secret", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
	}
	second := managedFixture(2, "cred-2", "u2", "p2")
	second.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "own", Name: "Own", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
	}
	_, err := srv.Sync(context.Background(), []sourcestream.ManagedServerSource{first, second})
	require.NoError(t, err)

	// Craft a forged stateless continuation point in gopcua ViewService format:
	// [offset uint32][maxRefs uint32][encoded BrowseDescription pointing at Source 1's folder].
	bdBytes, err := ua.Encode(&ua.BrowseDescription{
		NodeID:          srv.sources[1].folder,
		BrowseDirection: ua.BrowseDirectionForward,
		ReferenceTypeID: ua.NewNumericNodeID(0, id.HasComponent),
		IncludeSubtypes: true,
		ResultMask:      uint32(ua.BrowseResultMaskAll),
	})
	require.NoError(t, err)
	forgedCP := make([]byte, 8+len(bdBytes))
	binary.LittleEndian.PutUint32(forgedCP[0:4], 0)
	binary.LittleEndian.PutUint32(forgedCP[4:8], 10)
	copy(forgedCP[8:], bdBytes)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Unauthenticated BrowseNext over TCP must be denied with StatusBadUserAccessDenied.
	unauthSC := openTestSecureChannel(t, ctx, srv.endpointURL(), noneChannelConfig())
	err = unauthSC.SendRequest(ctx, &ua.BrowseNextRequest{
		ReleaseContinuationPoints: false,
		ContinuationPoints:        [][]byte{forgedCP},
	}, ua.NewNumericNodeID(0, 12345), func(ua.Response) error { return nil })
	require.ErrorIs(t, err, ua.StatusBadUserAccessDenied)

	// 2. Authenticated Source 2 session sending forged BrowseNext for Source 1 must get BadContinuationPointInvalid.
	var c2CreateResp *ua.CreateSessionResponse
	require.NoError(t, unauthSC.SendRequest(ctx, &ua.CreateSessionRequest{
		ClientDescription:       &ua.ApplicationDescription{ApplicationURI: "urn:tier0:test:source2"},
		EndpointURL:             srv.endpointURL(),
		SessionName:             "source2-browsenext",
		RequestedSessionTimeout: 60_000,
	}, nil, func(v ua.Response) error {
		c2CreateResp = v.(*ua.CreateSessionResponse)
		return nil
	}))
	require.NoError(t, unauthSC.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID: "username",
			UserName: srv.sources[2].username,
			Password: []byte(second.Credential.Secret),
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, c2CreateResp.AuthenticationToken, func(ua.Response) error { return nil }))

	for _, release := range []bool{false, true} {
		var resp *ua.BrowseNextResponse
		require.NoError(t, unauthSC.SendRequest(ctx, &ua.BrowseNextRequest{
			ReleaseContinuationPoints: release,
			ContinuationPoints:        [][]byte{forgedCP},
		}, c2CreateResp.AuthenticationToken, func(v ua.Response) error {
			resp = v.(*ua.BrowseNextResponse)
			return nil
		}))
		require.Len(t, resp.Results, 1)
		require.Equal(t, ua.StatusBadContinuationPointInvalid, resp.Results[0].StatusCode)
		require.Empty(t, resp.Results[0].References)
	}
}

func TestManagedSessionValidationChannelBindingAndCloseRevocation(t *testing.T) {
	srv := startManaged(t)
	plainSource := managedFixture(1, "cred-1", "u1", "p1")
	plainSource.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "a", Name: "A", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
	}
	secSource := managedFixture(2, "cred-2", "u2", "p2")
	secSource.Definition.OPCUA.SecurityMode = "SignAndEncrypt"
	secSource.Definition.OPCUA.SecurityPolicy = "Basic256Sha256"
	secSource.Definition.OPCUA.ServerNodes = []sourcestream.OPCUAServerNode{
		{ID: "b", Name: "B", NodeClass: "Variable", DataType: "Double", Direction: "bidirectional"},
	}
	_, err := srv.Sync(context.Background(), []sourcestream.ManagedServerSource{plainSource, secSource})
	require.NoError(t, err)
	nodeA := srv.sources[1].points["a"].nodeID
	user1 := srv.sources[1].username
	user2 := srv.sources[2].username

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Forged AuthenticationToken (without CreateSession) must fail ActivateSession with StatusBadSessionIDInvalid.
	chA := openTestSecureChannel(t, ctx, srv.endpointURL(), noneChannelConfig())
	forgedToken := ua.NewNumericNodeID(0, 777777)
	err = chA.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID: "username",
			UserName: user1,
			Password: []byte(plainSource.Credential.Secret),
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, forgedToken, func(ua.Response) error { return nil })
	require.ErrorIs(t, err, ua.StatusBadSessionIDInvalid)
	srv.mu.Lock()
	_, forgedRegistered := srv.identities[forgedToken.String()]
	srv.mu.Unlock()
	require.False(t, forgedRegistered)

	// 2. Secured channel with valid session & RSA password but forged ClientSignature must fail with StatusBadSecurityChecksFailed.
	secCfg, clientCertDER, _ := secureChannelConfig(t, srv.certificate)
	chSec := openTestSecureChannel(t, ctx, srv.endpointURL(), secCfg)
	clientNonce := make([]byte, 32)
	_, err = rand.Read(clientNonce)
	require.NoError(t, err)
	var secCreateResp *ua.CreateSessionResponse
	require.NoError(t, chSec.SendRequest(ctx, &ua.CreateSessionRequest{
		ClientDescription:       &ua.ApplicationDescription{ApplicationURI: "urn:tier0:test:managed-client"},
		EndpointURL:             srv.endpointURL(),
		SessionName:             "bad-signature-session",
		ClientNonce:             clientNonce,
		ClientCertificate:       clientCertDER,
		RequestedSessionTimeout: 60_000,
	}, nil, func(v ua.Response) error {
		secCreateResp = v.(*ua.CreateSessionResponse)
		return nil
	}))
	encPass, encAlg, err := chSec.EncryptUserPassword(ua.SecurityPolicyURIBasic256Sha256, secSource.Credential.Secret, secCreateResp.ServerCertificate, secCreateResp.ServerNonce)
	require.NoError(t, err)
	err = chSec.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{
			Algorithm: "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256",
			Signature: []byte("forged-invalid-signature"),
		},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID:            "username",
			UserName:            user2,
			Password:            encPass,
			EncryptionAlgorithm: encAlg,
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, secCreateResp.AuthenticationToken, func(ua.Response) error { return nil })
	require.ErrorIs(t, err, ua.StatusBadSecurityChecksFailed)
	srv.mu.Lock()
	_, badSigRegistered := srv.identities[secCreateResp.AuthenticationToken.String()]
	srv.mu.Unlock()
	require.False(t, badSigRegistered)

	// 3. Legitimate CreateSession + ActivateSession on Channel A succeeds.
	var createResp *ua.CreateSessionResponse
	require.NoError(t, chA.SendRequest(ctx, &ua.CreateSessionRequest{
		ClientDescription:       &ua.ApplicationDescription{ApplicationURI: "urn:tier0:test:channel-a"},
		EndpointURL:             srv.endpointURL(),
		SessionName:             "channel-a-session",
		RequestedSessionTimeout: 60_000,
	}, nil, func(v ua.Response) error {
		createResp = v.(*ua.CreateSessionResponse)
		return nil
	}))
	authToken := createResp.AuthenticationToken
	require.NoError(t, chA.SendRequest(ctx, &ua.ActivateSessionRequest{
		ClientSignature: &ua.SignatureData{},
		UserIdentityToken: ua.NewExtensionObject(&ua.UserNameIdentityToken{
			PolicyID: "username",
			UserName: user1,
			Password: []byte(plainSource.Credential.Secret),
		}),
		UserTokenSignature: &ua.SignatureData{},
	}, authToken, func(ua.Response) error { return nil }))

	readNodeA := func(ch *uasc.SecureChannel) ua.StatusCode {
		var status ua.StatusCode
		err := ch.SendRequest(ctx, &ua.ReadRequest{
			NodesToRead: []*ua.ReadValueID{{NodeID: nodeA, AttributeID: ua.AttributeIDValue}},
		}, authToken, func(v ua.Response) error {
			status = v.(*ua.ReadResponse).Results[0].Status
			return nil
		})
		require.NoError(t, err)
		return status
	}

	// Channel A can read its node (BadWaitingForInitialData proves auth succeeded).
	require.Equal(t, ua.StatusBadWaitingForInitialData, readNodeA(chA))

	// 4. Channel B cannot hijack Channel A's AuthenticationToken for Read or CloseSession.
	chB := openTestSecureChannel(t, ctx, srv.endpointURL(), noneChannelConfig())
	require.Equal(t, ua.StatusBadUserAccessDenied, readNodeA(chB))
	err = chB.SendRequest(ctx, &ua.CloseSessionRequest{DeleteSubscriptions: true}, authToken, func(ua.Response) error { return nil })
	require.ErrorIs(t, err, ua.StatusBadUserAccessDenied)
	// Channel A's session is still alive after Channel B's failed close attempt.
	require.Equal(t, ua.StatusBadWaitingForInitialData, readNodeA(chA))

	// 5. Channel A closes its session -> identity is deleted and subsequent Read is rejected.
	require.NoError(t, chA.SendRequest(ctx, &ua.CloseSessionRequest{DeleteSubscriptions: true}, authToken, func(ua.Response) error { return nil }))
	srv.mu.Lock()
	_, stillPresent := srv.identities[authToken.String()]
	srv.mu.Unlock()
	require.False(t, stillPresent, "CloseSession must remove token from m.identities")
	require.Equal(t, ua.StatusBadUserAccessDenied, readNodeA(chA), "closed session token must not remain usable")
}
