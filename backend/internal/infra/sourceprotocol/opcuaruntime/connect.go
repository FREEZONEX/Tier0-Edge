package opcuaruntime

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"

	"backend/internal/domain/sourcestream"
)

// Default UA service request timeout and requested session inactivity timeout.
const (
	requestTimeout = 6 * time.Second
	sessionTimeout = 10 * time.Minute
)

// maxServerCertificatePEM is the PEM length the Node adapter accepted for
// the pinned server certificate.
const maxServerCertificatePEM = 65536

// untrustedServerCertificate is the node-opcua status for a server whose
// certificate the Source did not pin; the discovery and channel checks both
// report it as the diagnostic code.
var untrustedServerCertificate = statusError{ua.StatusBadCertificateUntrusted}

// securityPolicyURIs maps the SecurityPolicy names of node-opcua to the URIs
// gopcua implements. Names outside the map are valid Source configuration
// but unsupported here, and must fail instead of downgrade.
var securityPolicyURIs = map[string]string{
	"None":                  ua.SecurityPolicyURINone,
	"Basic128Rsa15":         ua.SecurityPolicyURIBasic128Rsa15,
	"Basic256":              ua.SecurityPolicyURIBasic256,
	"Basic256Sha256":        ua.SecurityPolicyURIBasic256Sha256,
	"Aes128_Sha256_RsaOaep": ua.SecurityPolicyURIAes128Sha256RsaOaep,
	"Aes256_Sha256_RsaPss":  ua.SecurityPolicyURIAes256Sha256RsaPss,
}

// sessionStatuses are service results only CreateSession and ActivateSession
// can answer with. They classify a failed client.Connect as a session
// failure; every other error stays a transport or endpoint failure.
var sessionStatuses = map[ua.StatusCode]bool{
	ua.StatusBadSessionIDInvalid:            true,
	ua.StatusBadSessionClosed:               true,
	ua.StatusBadSessionNotActivated:         true,
	ua.StatusBadIdentityTokenInvalid:        true,
	ua.StatusBadIdentityTokenRejected:       true,
	ua.StatusBadUserAccessDenied:            true,
	ua.StatusBadUserSignatureInvalid:        true,
	ua.StatusBadApplicationSignatureInvalid: true,
	ua.StatusBadNoValidCertificates:         true,
	ua.StatusBadServerURIInvalid:            true,
	ua.StatusBadTooManySessions:             true,
	ua.StatusBadNonceInvalid:                true,
}

// gopcuaConnector opens sessions through gopcua.
type gopcuaConnector struct {
	certificates store
}

func newGOPCUAConnector(certificates store) *gopcuaConnector {
	return &gopcuaConnector{certificates: certificates}
}

// Connect implements Connector.
func (c *gopcuaConnector) Connect(ctx context.Context, body Request, lease Lease) (connection, error) {
	definition, err := validateClient(body, false)
	if err != nil {
		return nil, err
	}
	config := definition.OPCUA

	// The pinned server certificate must be exactly one CERTIFICATE block,
	// as the Node adapter's X509Certificate parse demanded.
	pinned, err := pinnedServerCertificate(config.ServerCertificate)
	if err != nil {
		return nil, err
	}
	// A credential may also carry the CA that has to anchor the pinned
	// certificate. The pin still names one exact certificate; the CA can only
	// reject it, never widen trust.
	ca, err := optionalCA(body.Credential.Values["caCertificatePem"])
	if err != nil {
		return nil, credentialFailure(err)
	}

	// A user-supplied identity needs both parts and a secured channel; the
	// store identity and its trust directory stand in for node-opcua's
	// certificate manager. Every failure here is a credential failure.
	if hasUserIdentity(body.Credential.Values) && config.SecurityMode == "None" {
		return nil, fail(codeCredentialInvalid)
	}
	uri, ok := securityPolicyURIs[config.SecurityPolicy]
	if !ok {
		return nil, fail(codeSecurityUnsupported)
	}
	mode := ua.MessageSecurityModeFromString(config.SecurityMode)
	var clientIdentity *identity
	if mode != ua.MessageSecurityModeNone || body.Credential.Kind != "" {
		clientIdentity, err = c.certificates.clientIdentity(ctx, body.SourceID, pinned, body.Credential.Values)
		if err != nil {
			return nil, credentialFailure(err)
		}
		if err := c.certificates.trustServer(ctx, body.SourceID, pinned); err != nil {
			return nil, credentialFailure(err)
		}
	}

	// Discovery runs unencrypted, like the Node adapter's endpoint probe.
	// The selected endpoint's own certificate is compared byte for byte
	// before any credential leaves this process.
	timeout := requestTimeout
	if config.RequestTimeoutMs > 0 {
		timeout = time.Duration(config.RequestTimeoutMs) * time.Millisecond
	}
	endpoints, err := opcua.GetEndpoints(ctx, definition.Endpoint, discoveryOptions(timeout)...)
	if err != nil {
		return nil, failWith(codeDeviceConnectFailed, err)
	}
	endpoint, err := opcua.SelectEndpoint(endpoints, uri, mode)
	if err != nil {
		return nil, failWith(codeDeviceConnectFailed, err)
	}
	if !endpointAccepts(endpoint, pinned, mode) {
		return nil, failWith(codeDeviceConnectFailed, untrustedServerCertificate)
	}

	// The channel re-checks the certificate the peer announces in the OPN
	// response, again before any message carrying a credential is sent.
	// None mode exchanges no certificate, so there is nothing to verify.
	requestedSessionTimeout := sessionTimeout
	if config.SessionTimeoutMs > 0 {
		requestedSessionTimeout = time.Duration(config.SessionTimeoutMs) * time.Millisecond
	}
	options := clientOptions(endpoint, clientIdentity, body.Credential, lease, timeout, requestedSessionTimeout)
	if mode != ua.MessageSecurityModeNone {
		options = append(options, opcua.VerifyRemoteCertificate(func(cert []byte) error {
			if pinned == nil || !bytes.Equal(cert, pinned.Raw) {
				return untrustedServerCertificate
			}
			if ca != nil && !anchoredBy(pinned, ca) {
				return untrustedServerCertificate
			}
			return nil
		}))
	}

	client, err := opcua.NewClient(definition.Endpoint, options...)
	if err != nil {
		return nil, credentialFailure(err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close(ctx)
		var peerStatus ua.StatusCode
		if mode != ua.MessageSecurityModeNone && !errors.Is(err, untrustedServerCertificate) &&
			errors.As(err, &peerStatus) && peerStatus == ua.StatusBadCertificateUntrusted {
			return nil, failWith(codeClientCertificateUntrusted, err)
		}
		return nil, connectFailure(err)
	}

	active := client.Session()
	if active == nil {
		_ = client.Close(ctx)
		return nil, fail(codeDeviceSessionFailed)
	}
	return &gopcuaConnection{client: client, revisedTimeout: active.RevisedTimeout()}, nil
}

// pinnedServerCertificate parses the Source's pinned server certificate. An
// empty value pins nothing.
func pinnedServerCertificate(pem string) (*x509.Certificate, error) {
	if strings.TrimSpace(pem) == "" {
		return nil, nil
	}
	if len(pem) > maxServerCertificatePEM || strings.Count(pem, "-----BEGIN") != 1 ||
		!strings.HasPrefix(strings.TrimLeft(pem, " \t\r\n"), "-----BEGIN CERTIFICATE-----") ||
		!strings.HasSuffix(strings.TrimRight(pem, " \t\r\n"), "-----END CERTIFICATE-----") {
		return nil, fail(codeProtocolFailed)
	}
	certificate, err := parseSingleCertificatePEM(pem)
	if err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	return certificate, nil
}

// optionalCA parses the CA certificate a credential may carry. Absent means the
// pinned server certificate is the only trust anchor.
func optionalCA(pem string) (*x509.Certificate, error) {
	if strings.TrimSpace(pem) == "" {
		return nil, nil
	}
	return parseSingleCertificatePEM(pem)
}

// anchoredBy reports whether the pinned certificate is the CA itself or is
// signed by it, including the certificate's own validity window.
func anchoredBy(pinned, ca *x509.Certificate) bool {
	if bytes.Equal(pinned.Raw, ca.Raw) {
		return true
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err := pinned.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	return err == nil
}

// hasUserIdentity reports whether the credential carried its own client
// certificate pair, which authenticate the user by X.509.
func hasUserIdentity(values map[string]string) bool {
	return values["clientCertificatePem"] != ""
}

// credentialFailure maps identity preparation to the Node adapter's
// credential error, keeping failures that already carry a code.
func credentialFailure(err error) error {
	var coded *Error
	if errors.As(err, &coded) {
		return err
	}
	return failWith(codeCredentialInvalid, err)
}

// connectFailure splits a failed client.Connect the way the Node adapter's
// failureCode did: results the session services answered are session
// failures, everything else is a transport or endpoint failure. gopcua runs
// the stages inside one call, so the split goes by the error's origin.
func connectFailure(err error) error {
	var status ua.StatusCode
	if errors.As(err, &status) && sessionStatuses[status] {
		return failWith(codeDeviceSessionFailed, err)
	}
	return failWith(codeDeviceConnectFailed, err)
}

// endpointAccepts pins the server certificate already at discovery. None
// exchanges no certificate, so a pinned certificate is simply unused there,
// exactly as node-opcua ignored its serverCertificate option on a None
// channel. A secured mode must announce the pinned certificate byte for
// byte; without one is what node-opcua rejected as untrusted.
func endpointAccepts(endpoint *ua.EndpointDescription, pinned *x509.Certificate, mode ua.MessageSecurityMode) bool {
	if mode == ua.MessageSecurityModeNone {
		return true
	}
	return pinned != nil && bytes.Equal(endpoint.ServerCertificate, pinned.Raw)
}

// discoveryOptions keeps the endpoint probe short and unencrypted.
func discoveryOptions(timeout time.Duration) []opcua.Option {
	return []opcua.Option{
		opcua.RequestTimeout(timeout),
		opcua.DialTimeout(requestTimeout),
	}
}

// clientOptions mirrors OPCUAClient.create of the Node adapter: the same
// application name, transport and session timeouts, no reconnection, and the
// identity the certificate store prepared. The user token follows the Node
// adapter exactly: a basic credential authenticates by user name, everything
// else is anonymous while the certificate secures the channel itself.
func clientOptions(endpoint *ua.EndpointDescription, identity *identity, credential sourcestream.Credential, lease Lease, timeout, requestedSessionTimeout time.Duration) []opcua.Option {
	authType := ua.UserTokenTypeAnonymous
	if credential.Kind == "basic" {
		authType = ua.UserTokenTypeUserName
	}

	options := []opcua.Option{
		opcua.ApplicationName(applicationName),
		opcua.SecurityFromEndpoint(endpoint, authType),
		opcua.RequestTimeout(timeout),
		opcua.SessionTimeout(requestedSessionTimeout),
		opcua.AutoReconnect(false),
		opcua.StateChangedFunc(func(state opcua.ConnState) {
			// Disconnected and Closed arrive from the client's monitor
			// goroutine; the lease only marks the entry unusable and never
			// closes the connection from here.
			if (state == opcua.Disconnected || state == opcua.Closed) && lease.Invalidate != nil {
				lease.Invalidate()
			}
		}),
	}

	if identity != nil {
		options = append(options, opcua.Certificate(identity.Certificate), opcua.PrivateKey(identity.PrivateKey))
	}
	if authType == ua.UserTokenTypeUserName {
		options = append(options, opcua.AuthUsername(credential.Username, credential.Secret))
	}

	return options
}

// gopcuaConnection is one authenticated gopcua session. Every method
// forwards to the client; Close is idempotent.
type gopcuaConnection struct {
	client         *opcua.Client
	revisedTimeout time.Duration

	closeOnce sync.Once
}

func (c *gopcuaConnection) RevisedTimeout() time.Duration { return c.revisedTimeout }

func (c *gopcuaConnection) Read(ctx context.Context, nodes ...*ua.ReadValueID) ([]*ua.DataValue, error) {
	res, err := c.client.Read(ctx, &ua.ReadRequest{NodesToRead: nodes})
	if err != nil {
		return nil, err
	}
	return res.Results, nil
}

func (c *gopcuaConnection) Browse(ctx context.Context, description *ua.BrowseDescription) (*ua.BrowseResult, error) {
	res, err := c.client.Browse(ctx, &ua.BrowseRequest{NodesToBrowse: []*ua.BrowseDescription{description}})
	if err != nil {
		return nil, err
	}
	if len(res.Results) != 1 {
		return nil, errors.New("opcua: expected one browse result")
	}
	return res.Results[0], nil
}

func (c *gopcuaConnection) BrowseNext(ctx context.Context, point []byte, release bool) (*ua.BrowseResult, error) {
	res, err := c.client.BrowseNext(ctx, &ua.BrowseNextRequest{ContinuationPoints: [][]byte{point}, ReleaseContinuationPoints: release})
	if err != nil {
		return nil, err
	}
	if len(res.Results) != 1 {
		return nil, errors.New("opcua: expected one browse result")
	}
	return res.Results[0], nil
}

func (c *gopcuaConnection) Write(ctx context.Context, value *ua.WriteValue) (ua.StatusCode, error) {
	res, err := c.client.Write(ctx, &ua.WriteRequest{NodesToWrite: []*ua.WriteValue{value}})
	if err != nil {
		return ua.StatusBad, err
	}
	if len(res.Results) != 1 {
		return ua.StatusBad, errors.New("opcua: expected one write result")
	}
	status := res.Results[0]
	return status, statusFailure(status)
}

func (c *gopcuaConnection) Call(ctx context.Context, request *ua.CallMethodRequest) (*ua.CallMethodResult, error) {
	res, err := c.client.Call(ctx, request)
	if err != nil {
		return nil, err
	}
	return res, statusFailure(res.StatusCode)
}

func (c *gopcuaConnection) NamespaceArray(ctx context.Context) ([]string, error) {
	return c.client.NamespaceArray(ctx)
}

func (c *gopcuaConnection) Subscribe(ctx context.Context, params *opcua.SubscriptionParameters, notify chan<- *opcua.PublishNotificationData) (subscription, error) {
	sub, err := c.client.Subscribe(ctx, params, notify)
	if err != nil {
		return nil, err
	}
	return &gopcuaSubscription{sub: sub}, nil
}

func (c *gopcuaConnection) setPublishingMode(ctx context.Context, subscriptionID uint32, enabled bool) error {
	req := &ua.SetPublishingModeRequest{SubscriptionIDs: []uint32{subscriptionID}, PublishingEnabled: enabled}
	return c.client.Send(ctx, req, func(response ua.Response) error {
		res, ok := response.(*ua.SetPublishingModeResponse)
		if !ok || len(res.Results) != 1 {
			return fail(codeProtocolFailed)
		}
		return statusFailure(res.Results[0])
	})
}

// Close closes the session and the transport. The pool may close a
// connection that already reported itself unusable, so a second Close is a
// no-op instead of an error.
func (c *gopcuaConnection) Close(ctx context.Context) error {
	var err error
	c.closeOnce.Do(func() { err = c.client.Close(ctx) })
	return err
}

// gopcuaSubscription is one created subscription.
type gopcuaSubscription struct {
	sub *opcua.Subscription
}

func (s *gopcuaSubscription) RevisedPublishingInterval() time.Duration {
	return s.sub.RevisedPublishingInterval
}

func (s *gopcuaSubscription) modify(ctx context.Context, params opcua.SubscriptionParameters) error {
	_, err := s.sub.ModifySubscription(ctx, params)
	return err
}

func (s *gopcuaSubscription) Monitor(ctx context.Context, items ...*ua.MonitoredItemCreateRequest) (*ua.CreateMonitoredItemsResponse, error) {
	return s.sub.Monitor(ctx, ua.TimestampsToReturnBoth, items...)
}

func (s *gopcuaSubscription) Unmonitor(ctx context.Context, ids ...uint32) (*ua.DeleteMonitoredItemsResponse, error) {
	return s.sub.Unmonitor(ctx, ids...)
}

func (s *gopcuaSubscription) Cancel(ctx context.Context) error {
	return s.sub.Cancel(ctx)
}
