package opcuaruntime

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/gopcua/opcua/id"
	"github.com/gopcua/opcua/server"
	"github.com/gopcua/opcua/ua"
	"github.com/gopcua/opcua/uasc"

	"backend/internal/domain/sourcestream"
)

// Validate checks one Server-role Source request.
func (m *managedServer) Validate(body Request) error {
	return validateManaged(body)
}

// validateManaged enforces the declaration rules of a managed Source.
func validateManaged(body Request) error {
	definition := body.Definition
	if body.SourceID < 1 || definition.OPCUA == nil || definition.Protocol != sourcestream.OPCUA ||
		definition.ConnectionRole() != sourcestream.ServerRole || definition.Endpoint != "opc.tcp://managed" {
		return fail(codeCredentialInvalid)
	}
	if body.Credential.Kind != "basic" || body.Credential.Username == "" || body.Credential.Secret == "" ||
		len(body.Credential.Username) > 128 || len(body.Credential.Secret) > 4096 {
		return fail(codeCredentialInvalid)
	}
	if !validCredentialRef(definition.CredentialRef) {
		return fail(codeCredentialInvalid)
	}
	options := definition.OPCUA
	encrypted := options.SecurityMode == "SignAndEncrypt" && options.SecurityPolicy == "Basic256Sha256"
	plain := options.SecurityMode == "None" && options.SecurityPolicy == "None"
	if !encrypted && !plain {
		return fail(codeProtocolFailed)
	}
	if len(options.ServerNodes) == 0 || len(options.ServerNodes) > 1000 {
		return fail(codeProtocolFailed)
	}
	if len(options.NodeIDs) > 1000 {
		return fail(codeProtocolFailed)
	}
	declared := make(map[string]bool, len(options.ServerNodes))
	for _, node := range options.ServerNodes {
		if !validServerNodeID(node.ID) || declared[node.ID] || strings.TrimSpace(node.Name) == "" || len([]rune(node.Name)) > 63 {
			return fail(codeProtocolFailed)
		}
		declared[node.ID] = true
		switch node.DataType {
		case "Double", "Int32", "Boolean", "String":
		default:
			return fail(codeProtocolFailed)
		}
		switch node.Direction {
		case "ingress", "egress", "bidirectional":
		default:
			return fail(codeProtocolFailed)
		}
		switch node.NodeClass {
		case "Variable":
		case "Method":
			if node.Direction != "ingress" || node.DataType != "String" {
				return fail(codeProtocolFailed)
			}
		default:
			return fail(codeProtocolFailed)
		}
	}
	for _, id := range options.NodeIDs {
		if !declared[id] {
			return fail(codeResourceScope)
		}
	}
	return nil
}

// validCredentialRef keeps the namespace path segment unambiguous.
func validCredentialRef(ref string) bool {
	if ref == "" || len(ref) > 80 {
		return false
	}
	for _, char := range ref {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
			return false
		}
	}
	return true
}

// validServerNodeID bounds one declared node identifier.
func validServerNodeID(id string) bool {
	if id == "" || len(id) > 63 {
		return false
	}
	first := id[0]
	if !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z') {
		return false
	}
	for _, char := range id {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '_' || char == '-') {
			return false
		}
	}
	return true
}

// Sync installs, renews and removes the leased Sources.
func (m *managedServer) Sync(ctx context.Context, sources []sourcestream.ManagedServerSource) (json.RawMessage, error) {
	if len(sources) > 200 {
		return nil, fail(codeProtocolFailed)
	}
	if len(sources) > 0 {
		if err := m.EnsureStarted(ctx); err != nil {
			return nil, err
		}
	}
	seen := map[int64]bool{}
	for _, source := range sources {
		if seen[source.SourceID] {
			return nil, fail(codeProtocolFailed)
		}
		seen[source.SourceID] = true
		body := Request{SourceID: source.SourceID, Definition: source.Definition, Credential: source.Credential}
		if err := validateManaged(body); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Withdraw Sources that are no longer leased.
	for id := range m.sources {
		if !seen[id] {
			m.removeSourceLocked(id)
		}
	}
	for _, source := range sources {
		signature := managedSignature(source)
		current := m.sources[source.SourceID]
		if current != nil && current.signature == signature {
			current.expiresAt = time.Now().Add(m.cfg.ManagedLease)
			continue
		}
		if current != nil {
			m.removeSourceLocked(source.SourceID)
		}
		if err := m.installSourceLocked(source, signature); err != nil {
			return nil, err
		}
	}
	status := map[string]any{"sources": len(m.sources), "endpoint": m.endpointURL(), "leaseMs": m.cfg.ManagedLease.Milliseconds()}
	return mustJSON(status), nil
}

// managedSignature identifies a Source whose nodes and account are unchanged.
func managedSignature(source sourcestream.ManagedServerSource) string {
	payload := mustJSON(map[string]any{
		"credential": source.Credential,
		"ref":        source.Definition.CredentialRef,
		"opcua":      source.Definition.OPCUA,
	})
	digest := sha256.Sum256(payload)
	return fmt.Sprintf("%x", digest)
}

// endpointURL is the address remote clients use.
func (m *managedServer) endpointURL() string {
	return fmt.Sprintf("opc.tcp://%s:%d/tier0/source", m.hostname, m.port)
}

// EnsureStarted creates the listener on first use.
func (m *managedServer) EnsureStarted(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	if m.closed {
		m.mu.Unlock()
		return fail(codeUnavailable)
	}
	m.mu.Unlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started {
		return nil
	}
	certificate, privateKey, err := loadOrCreateServerIdentity(filepath.Join(m.cfg.PKIRoot, "managed-server"), m.hostname)
	if err != nil {
		return failWith(codeUnavailable, err)
	}
	m.certificate, m.privateKey = certificate, privateKey
	namespace := newManagedNamespace()
	library := server.New(
		server.EndPoint(m.hostname, m.port),
		server.EndPointURL(m.endpointURL()),
		server.Certificate(m.certificate),
		server.PrivateKey(m.privateKey),
		server.SessionLimit(128),
		server.EnableSecurity(ua.SecurityPolicyURINone, ua.MessageSecurityModeNone),
		server.EnableSecurity(ua.SecurityPolicyURIBasic256Sha256, ua.MessageSecurityModeSignAndEncrypt),
		server.EnableAuthMode(ua.UserTokenTypeUserName),
	)
	m.namespace = namespace
	namespace.SetID(uint16(library.AddNamespace(namespace)))
	m.server = library
	// Every service that carries identity is replaced before Start so the
	// library's default handlers never run: they ignore the user token and
	// check no ownership at all.
	library.RegisterHandler(id.ActivateSessionRequest_Encoding_DefaultBinary, m.activateSession)
	library.RegisterHandler(id.CloseSessionRequest_Encoding_DefaultBinary, m.closeSession)
	library.RegisterHandler(id.ReadRequest_Encoding_DefaultBinary, m.read)
	library.RegisterHandler(id.WriteRequest_Encoding_DefaultBinary, m.write)
	library.RegisterHandler(id.BrowseRequest_Encoding_DefaultBinary, m.browse)
	library.RegisterHandler(id.BrowseNextRequest_Encoding_DefaultBinary, m.browseNext)
	library.RegisterHandler(id.CreateMonitoredItemsRequest_Encoding_DefaultBinary, m.createMonitoredItems)
	library.RegisterHandler(id.CallRequest_Encoding_DefaultBinary, m.call)
	if err := library.Start(ctx); err != nil {
		m.server = nil
		return failWith(codeUnavailable, err)
	}
	m.started = true
	go m.expireSources()
	return nil
}

// expireSources withdraws Sources whose lease was not renewed and clears the
// identities and watchers that belonged to them.
func (m *managedServer) expireSources() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.mu.Lock()
			now := time.Now()
			for id, source := range m.sources {
				if now.After(source.expiresAt) {
					m.removeSourceLocked(id)
				}
			}
			m.mu.Unlock()
		}
	}
}

// installSourceLocked creates the Source's subtree, account and nodes.
func (m *managedServer) installSourceLocked(source sourcestream.ManagedServerSource, signature string) error {
	if m.namespace == nil {
		return fail(codeUnavailable)
	}
	options := source.Definition.OPCUA
	prefix := fmt.Sprintf("source/%d/%s/", source.SourceID, source.Definition.CredentialRef)
	namespaceID := m.namespace.ID()
	folderID := ua.NewStringNodeID(namespaceID, prefix+"$root")
	roleID := ua.NewStringNodeID(namespaceID, prefix+"$role")
	name := source.Definition.Name
	if name == "" {
		name = fmt.Sprintf("Source %d", source.SourceID)
	}
	folder := server.NewFolderNode(folderID, name)
	m.namespace.addReference(m.namespace.Objects().ID(), folder, id.Organizes)

	installed := &managedSource{
		sourceID: source.SourceID, definition: source.Definition, credential: source.Credential,
		username:  fmt.Sprintf("source:%d:%s:%s", source.SourceID, source.Definition.CredentialRef, source.Credential.Username),
		signature: signature, expiresAt: time.Now().Add(m.cfg.ManagedLease),
		folder: folderID, role: roleID, points: map[string]*managedPoint{}, watchers: map[*managedWatcher]struct{}{},
		accessPolicy: options.SecurityPolicy,
	}
	for _, node := range options.ServerNodes {
		nodeID := ua.NewStringNodeID(namespaceID, prefix+node.ID)
		if node.NodeClass == "Method" {
			method := server.NewNode(nodeID, server.Attributes{
				ua.AttributeIDNodeClass:   server.DataValueFromValue(uint32(ua.NodeClassMethod)),
				ua.AttributeIDBrowseName:  server.DataValueFromValue(&ua.QualifiedName{NamespaceIndex: namespaceID, Name: node.Name}),
				ua.AttributeIDDisplayName: server.DataValueFromValue(ua.NewLocalizedText(node.Name)),
				ua.AttributeIDExecutable:  server.DataValueFromValue(true),
			}, nil, nil)
			m.namespace.addReference(folderID, method, id.HasComponent)
			installed.points[node.ID] = &managedPoint{node: node, nodeID: nodeID, method: true}
			continue
		}
		variable := server.NewVariableNode(nodeID, node.Name, nil)
		for attribute, value := range map[ua.AttributeID]*ua.DataValue{
			ua.AttributeIDDataType:        server.DataValueFromValue(dataTypeNodeID(node.DataType)),
			ua.AttributeIDValueRank:       server.DataValueFromValue(int32(-1)),
			ua.AttributeIDUserAccessLevel: server.DataValueFromValue(accessLevel(node.Direction)),
			ua.AttributeIDAccessLevel:     server.DataValueFromValue(accessLevel(node.Direction)),
		} {
			if err := variable.SetAttribute(attribute, value); err != nil {
				return failWith(codeProtocolFailed, err)
			}
		}
		m.namespace.addReference(folderID, variable, id.HasComponent)
		installed.points[node.ID] = &managedPoint{node: node, nodeID: nodeID, updatedAt: time.Now()}
	}
	m.sources[source.SourceID] = installed
	return nil
}

// accessLevel maps a declared direction to the OPC UA access flags.
func accessLevel(direction string) uint32 {
	switch direction {
	case "egress":
		return 1
	case "bidirectional":
		return 3
	default:
		return 3
	}
}

// removeSourceLocked withdraws one Source and everything bound to it.
func (m *managedServer) removeSourceLocked(sourceID int64) {
	source := m.sources[sourceID]
	if source == nil {
		return
	}
	delete(m.sources, sourceID)
	if m.namespace != nil && source.folder != nil {
		m.namespace.removeNode(source.folder)
	}
	for token, id := range m.identities {
		if id == sourceID {
			delete(m.identities, token)
			delete(m.identityChannels, token)
		}
	}
	for watcher := range source.watchers {
		select {
		case <-watcher.wake:
		default:
			close(watcher.wake)
		}
	}
}

// identitySource reports the Source a request is authenticated for, enforcing
// secure-channel binding and session liveness when invoked over a real channel.
func (m *managedServer) identitySource(sc *uasc.SecureChannel, header *ua.RequestHeader) (int64, bool) {
	if header == nil || header.AuthenticationToken == nil {
		return 0, false
	}
	key := header.AuthenticationToken.String()
	m.mu.Lock()
	id, ok := m.identities[key]
	boundChannel := m.identityChannels[key]
	m.mu.Unlock()
	if !ok {
		return 0, false
	}
	if sc != nil && boundChannel != sc {
		return 0, false
	}
	if sc != nil && m.server != nil && m.server.SessionService != nil && !m.server.SessionService.HasSession(header.AuthenticationToken) {
		m.mu.Lock()
		if m.identityChannels[key] == boundChannel {
			delete(m.identities, key)
			delete(m.identityChannels, key)
		}
		m.mu.Unlock()
		return 0, false
	}
	return id, true
}

// nodeSource reports the Source a node belongs to from its identifier path.
func nodeSource(nodeID *ua.NodeID, namespaceID uint16) (int64, bool) {
	if nodeID == nil || nodeID.Namespace() != namespaceID {
		return 0, false
	}
	text := nodeID.StringID()
	if !strings.HasPrefix(text, "source/") {
		return 0, false
	}
	rest := strings.TrimPrefix(text, "source/")
	index := strings.Index(rest, "/")
	if index <= 0 {
		return 0, false
	}
	var sourceID int64
	if _, err := fmt.Sscanf(rest[:index], "%d", &sourceID); err != nil {
		return 0, false
	}
	return sourceID, true
}

// activateSession authenticates the user token against the leased accounts,
// enforcing per-Source security policy, session existence, and channel binding.
func (m *managedServer) activateSession(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	activation, ok := request.(*ua.ActivateSessionRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	if activation.RequestHeader == nil || activation.RequestHeader.AuthenticationToken == nil {
		return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusBadSessionIDInvalid)}, nil
	}
	if sc != nil && m.server != nil && m.server.SessionService != nil {
		if !m.server.SessionService.HasSession(activation.RequestHeader.AuthenticationToken) {
			return nil, ua.StatusBadSessionIDInvalid
		}
	}
	identityToken := activation.UserIdentityToken
	if identityToken == nil || identityToken.Value == nil {
		return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusBadUserAccessDenied)}, nil
	}
	token, ok := identityToken.Value.(*ua.UserNameIdentityToken)
	if !ok || token == nil {
		// Anonymous and certificate tokens are not accepted: every leased
		// Source has its own account.
		return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusBadUserAccessDenied)}, nil
	}
	// A standard client appends the session's server nonce to the password
	// before encrypting; the library's session record is the only place the
	// nonce is known at this point.
	var sessionNonce []byte
	if m.server != nil {
		sessionNonce = m.server.SessionNonce(activation.RequestHeader.AuthenticationToken)
	}
	password, err := m.decryptPassword(token, sessionNonce)
	if err != nil {
		return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusBadUserAccessDenied)}, nil
	}
	var matchedSourceID int64
	var matched bool
	m.mu.Lock()
	for _, source := range m.sources {
		if source.username != token.UserName || time.Now().After(source.expiresAt) {
			continue
		}
		// NRD-01: enforce per-Source channel security policy and RSA password
		// encryption so a Basic256Sha256 Source can never be downgraded to None.
		if sc != nil && source.accessPolicy != "" && !strings.EqualFold(source.accessPolicy, "None") {
			if sc.SecurityMode() != ua.MessageSecurityModeSignAndEncrypt ||
				sc.SecurityPolicyURI() != ua.SecurityPolicyURIBasic256Sha256 ||
				!strings.Contains(strings.ToLower(token.EncryptionAlgorithm), "rsa") {
				continue
			}
		}
		if subtle.ConstantTimeCompare([]byte(password), []byte(source.credential.Secret)) != 1 {
			continue
		}
		matchedSourceID = source.sourceID
		matched = true
		break
	}
	m.mu.Unlock()
	if !matched {
		return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusBadUserAccessDenied)}, nil
	}
	key := activation.RequestHeader.AuthenticationToken.String()
	if sc != nil && m.server != nil && m.server.SessionService != nil {
		// Delegate to the library's SessionService to verify session liveness,
		// verify the client session signature on secured channels, and rotate
		// the session's server nonce before binding this identity.
		resp, err := m.server.SessionService.ActivateSession(sc, request, reqID)
		if err != nil {
			return nil, err
		}
		m.mu.Lock()
		if m.sources[matchedSourceID] == nil {
			m.mu.Unlock()
			return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusBadUserAccessDenied)}, nil
		}
		m.identities[key] = matchedSourceID
		m.identityChannels[key] = sc
		m.mu.Unlock()
		return resp, nil
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return nil, ua.StatusBadInternalError
	}
	m.mu.Lock()
	m.identities[key] = matchedSourceID
	m.identityChannels[key] = sc
	m.mu.Unlock()
	return &ua.ActivateSessionResponse{ResponseHeader: responseHeader(activation.RequestHeader, ua.StatusOK), ServerNonce: nonce}, nil
}

// closeSession revokes the managed identity bound to the authentication token
// and delegates session teardown to the library's SessionService.
func (m *managedServer) closeSession(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	closeRequest, ok := request.(*ua.CloseSessionRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	if closeRequest.RequestHeader != nil && closeRequest.RequestHeader.AuthenticationToken != nil {
		key := closeRequest.RequestHeader.AuthenticationToken.String()
		m.mu.Lock()
		if sc != nil && m.identityChannels[key] != nil && m.identityChannels[key] != sc {
			m.mu.Unlock()
			return nil, ua.StatusBadUserAccessDenied
		}
		delete(m.identities, key)
		delete(m.identityChannels, key)
		m.mu.Unlock()
	}
	if m.server != nil && m.server.SessionService != nil {
		return m.server.SessionService.CloseSession(sc, request, reqID)
	}
	return &ua.CloseSessionResponse{ResponseHeader: responseHeader(closeRequest.RequestHeader, ua.StatusOK)}, nil
}

// decryptPassword unwraps a user token password. On a secured channel the
// password is RSA encrypted; either OAEP-SHA1 or PKCS#1 v1.5 is accepted because
// clients differ. The decrypted block is [total length][password][server nonce]
// (OPC UA Part 4 §7.36.3); sessionNonce is the nonce of the requesting session,
// so the trailing nonce is split off and checked before the password is used.
func (m *managedServer) decryptPassword(token *ua.UserNameIdentityToken, sessionNonce []byte) (string, error) {
	raw := token.Password
	algorithm := strings.ToLower(token.EncryptionAlgorithm)
	if strings.Contains(algorithm, "rsa") {
		if m.privateKey == nil || len(raw) != m.privateKey.Size() {
			return "", errors.New("opcua: invalid RSA encrypted password payload")
		}
		var decrypted []byte
		var err error
		if strings.Contains(algorithm, "oaep") {
			decrypted, err = rsa.DecryptOAEP(sha1.New(), nil, m.privateKey, raw, nil)
			if err != nil {
				decrypted, err = rsa.DecryptPKCS1v15(nil, m.privateKey, raw)
			}
		} else {
			decrypted, err = rsa.DecryptPKCS1v15(nil, m.privateKey, raw)
			if err != nil {
				decrypted, err = rsa.DecryptOAEP(sha1.New(), nil, m.privateKey, raw, nil)
			}
		}
		if err != nil {
			return "", err
		}
		raw = decrypted
	}
	if len(raw) < 4 {
		return string(raw), nil
	}
	total := int(uint32(raw[0]) | uint32(raw[1])<<8 | uint32(raw[2])<<16 | uint32(raw[3])<<24)
	if total <= 0 || total > len(raw)-4 {
		return string(raw), nil
	}
	passwordLength := total - len(sessionNonce)
	if passwordLength < 0 {
		return "", errors.New("opcua: user token password shorter than the session nonce")
	}
	if len(sessionNonce) > 0 {
		nonce := raw[4+passwordLength : 4+total]
		if subtle.ConstantTimeCompare(nonce, sessionNonce) != 1 {
			return "", errors.New("opcua: user token nonce mismatch")
		}
	}
	return string(raw[4 : 4+passwordLength]), nil
}

// responseHeader builds the response header of one service answer.
func responseHeader(request *ua.RequestHeader, status ua.StatusCode) *ua.ResponseHeader {
	handle := uint32(0)
	if request != nil {
		handle = request.RequestHandle
	}
	return &ua.ResponseHeader{Timestamp: time.Now(), RequestHandle: handle, ServiceResult: status}
}

// read answers a Read request, refusing nodes of other Sources.
func (m *managedServer) read(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	readRequest, ok := request.(*ua.ReadRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	results := make([]*ua.DataValue, 0, len(readRequest.NodesToRead))
	sourceID, authenticated := m.identitySource(sc, readRequest.RequestHeader)
	namespaceID := m.namespaceID()
	for _, item := range readRequest.NodesToRead {
		if !authenticated {
			results = append(results, badValue(ua.StatusBadUserAccessDenied))
			continue
		}
		owner, ok := nodeSource(item.NodeID, namespaceID)
		if !ok || owner != sourceID {
			results = append(results, badValue(ua.StatusBadUserAccessDenied))
			continue
		}
		results = append(results, m.readValue(item.NodeID, item.AttributeID))
	}
	return &ua.ReadResponse{ResponseHeader: responseHeader(readRequest.RequestHeader, ua.StatusOK), Results: results}, nil
}

func badValue(status ua.StatusCode) *ua.DataValue {
	return &ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueStatusCode, Status: status}
}

// readValue reads one attribute of a managed node.
func (m *managedServer) readValue(nodeID *ua.NodeID, attribute ua.AttributeID) *ua.DataValue {
	if attribute == 0 {
		attribute = ua.AttributeIDValue
	}
	m.mu.Lock()
	point := m.findPointLocked(nodeID)
	m.mu.Unlock()
	if point == nil {
		return badValue(ua.StatusBadNodeIDUnknown)
	}
	if attribute == ua.AttributeIDValue {
		m.mu.Lock()
		value := point.value
		m.mu.Unlock()
		if value == nil {
			return badValue(ua.StatusBadWaitingForInitialData)
		}
		return cloneDataValue(value)
	}
	if m.namespace == nil {
		return badValue(ua.StatusBadNodeIDUnknown)
	}
	return m.namespace.Attribute(nodeID, attribute)
}

// findPointLocked locates a point by node ID.
func (m *managedServer) findPointLocked(nodeID *ua.NodeID) *managedPoint {
	namespaceID := m.namespaceID()
	owner, ok := nodeSource(nodeID, namespaceID)
	if !ok {
		return nil
	}
	source := m.sources[owner]
	if source == nil {
		return nil
	}
	prefix := fmt.Sprintf("source/%d/%s/", source.sourceID, source.definition.CredentialRef)
	id := strings.TrimPrefix(nodeID.StringID(), prefix)
	return source.points[id]
}

func cloneDataValue(value *ua.DataValue) *ua.DataValue {
	if value == nil {
		return badValue(ua.StatusBadWaitingForInitialData)
	}
	copied := *value
	return &copied
}

func (m *managedServer) namespaceID() uint16 {
	if m.namespace == nil {
		return 0
	}
	return m.namespace.ID()
}

// write answers a Write request, refusing read-only or foreign nodes.
func (m *managedServer) write(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	writeRequest, ok := request.(*ua.WriteRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	results := make([]ua.StatusCode, 0, len(writeRequest.NodesToWrite))
	sourceID, authenticated := m.identitySource(sc, writeRequest.RequestHeader)
	namespaceID := m.namespaceID()
	for _, item := range writeRequest.NodesToWrite {
		owner, ok := nodeSource(item.NodeID, namespaceID)
		if !authenticated || !ok || owner != sourceID {
			results = append(results, ua.StatusBadUserAccessDenied)
			continue
		}
		results = append(results, m.writeValue(item))
	}
	return &ua.WriteResponse{ResponseHeader: responseHeader(writeRequest.RequestHeader, ua.StatusOK), Results: results}, nil
}

// writeValue stores one remote write and notifies the Source's subscribers.
func (m *managedServer) writeValue(item *ua.WriteValue) ua.StatusCode {
	if item.AttributeID != 0 && item.AttributeID != ua.AttributeIDValue {
		return ua.StatusBadNotWritable
	}
	m.mu.Lock()
	point := m.findPointLocked(item.NodeID)
	if point == nil {
		m.mu.Unlock()
		return ua.StatusBadNodeIDUnknown
	}
	if point.method || point.node.Direction == "egress" {
		m.mu.Unlock()
		return ua.StatusBadNotWritable
	}
	if point.node.NodeClass == "Method" {
		m.mu.Unlock()
		return ua.StatusBadNotWritable
	}
	variant := item.Value
	if variant == nil || variant.Value == nil {
		m.mu.Unlock()
		return ua.StatusBadTypeMismatch
	}
	if !matchesNodeType(point.node.DataType, variant.Value) {
		m.mu.Unlock()
		return ua.StatusBadTypeMismatch
	}
	now := time.Now()
	point.value = &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueStatusCode | ua.DataValueSourceTimestamp,
		Value:           variant.Value,
		Status:          ua.StatusOK,
		SourceTimestamp: now,
	}
	point.updatedAt = now
	source := m.sourcesOfPointLocked(item.NodeID)
	if source != nil && m.server != nil {
		m.server.ChangeNotification(item.NodeID)
	}
	if source != nil {
		m.emitLocked(source, point.node.ID, point.value)
	}
	m.mu.Unlock()
	return ua.StatusOK
}

// sourcesOfPointLocked reports the Source that owns a node ID.
func (m *managedServer) sourcesOfPointLocked(nodeID *ua.NodeID) *managedSource {
	if m.namespace == nil {
		return nil
	}
	owner, ok := nodeSource(nodeID, m.namespace.ID())
	if !ok {
		return nil
	}
	return m.sources[owner]
}

// matchesNodeType checks a Variant against the declared node data type.
func matchesNodeType(dataType string, variant *ua.Variant) bool {
	switch dataType {
	case "Double":
		_, ok := variant.Value().(float64)
		return ok
	case "Int32":
		_, ok := variant.Value().(int32)
		return ok
	case "Boolean":
		_, ok := variant.Value().(bool)
		return ok
	case "String":
		_, ok := variant.Value().(string)
		return ok
	}
	return false
}

// emitLocked queues one event for every watcher of the Source that subscribed
// the node.
func (m *managedServer) emitLocked(source *managedSource, nodeID string, value *ua.DataValue) {
	event := map[string]any{
		"resourceRef": "opcua:" + nodeID,
		"data": map[string]any{
			"value":           rawJSONValue(value.Value),
			"sourceTimestamp": wireTime(value.SourceTimestamp, value.Has(ua.DataValueSourceTimestamp)),
			"statusCode":      statusName(value.Status),
			"good":            value.Status == ua.StatusOK,
		},
		"receivedAt": time.Now().UnixMilli(),
	}
	encoded := mustJSON(event)
	for watcher := range source.watchers {
		if len(watcher.ids) > 0 && !watcher.ids[nodeID] {
			continue
		}
		if len(watcher.pending) >= 1000 {
			continue
		}
		watcher.pending = append(watcher.pending, watchEvent{ResourceRef: "opcua:" + nodeID, Data: encoded, ReceivedAt: time.Now().UnixMilli()})
		select {
		case watcher.wake <- struct{}{}:
		default:
		}
	}
}

// rawJSONValue encodes one OPC UA value for Backend.
func rawJSONValue(variant *ua.Variant) any {
	if variant == nil {
		return nil
	}
	return jsonValue(variant)
}

// browse answers Browse requests inside the caller's own subtree.
func (m *managedServer) browse(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	browseRequest, ok := request.(*ua.BrowseRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	sourceID, authenticated := m.identitySource(sc, browseRequest.RequestHeader)
	namespaceID := m.namespaceID()
	results := make([]*ua.BrowseResult, 0, len(browseRequest.NodesToBrowse))
	for _, description := range browseRequest.NodesToBrowse {
		if !authenticated {
			results = append(results, &ua.BrowseResult{StatusCode: ua.StatusBadUserAccessDenied})
			continue
		}
		// The standard Objects folder is the entry point: it lists only the
		// caller's own Sources folder, never another Source's subtree.
		if description.NodeID != nil && description.NodeID.Namespace() == 0 && description.NodeID.IntID() == id.ObjectsFolder {
			results = append(results, m.browseOwnSources(sourceID))
			continue
		}
		owner, ok := nodeSource(description.NodeID, namespaceID)
		if !ok || owner != sourceID {
			results = append(results, &ua.BrowseResult{StatusCode: ua.StatusBadUserAccessDenied})
			continue
		}
		if m.namespace == nil {
			results = append(results, &ua.BrowseResult{StatusCode: ua.StatusBadNodeIDUnknown})
			continue
		}
		results = append(results, m.namespace.Browse(description))
	}
	return &ua.BrowseResponse{ResponseHeader: responseHeader(browseRequest.RequestHeader, ua.StatusOK), Results: results}, nil
}

// browseOwnSources lists the Sources folders of the authenticated caller.
func (m *managedServer) browseOwnSources(sourceID int64) *ua.BrowseResult {
	m.mu.Lock()
	source := m.sources[sourceID]
	m.mu.Unlock()
	result := &ua.BrowseResult{StatusCode: ua.StatusOK}
	if source == nil || m.namespace == nil {
		return result
	}
	if node := m.namespace.Node(source.folder); node != nil {
		name := "Sources"
		result.References = append(result.References, &ua.ReferenceDescription{
			ReferenceTypeID: ua.NewNumericNodeID(0, id.Organizes),
			IsForward:       true,
			NodeID:          ua.NewExpandedNodeID(node.ID(), "", 0),
			BrowseName:      &ua.QualifiedName{NamespaceIndex: node.ID().Namespace(), Name: name},
			DisplayName:     ua.NewLocalizedText(name),
			NodeClass:       ua.NodeClassObject,
		})
	}
	return result
}

// browseNext enforces authentication and rejects all continuation points
// because managedServer.browse never issues stateless continuation points.
func (m *managedServer) browseNext(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	browseNextRequest, ok := request.(*ua.BrowseNextRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	if _, authenticated := m.identitySource(sc, browseNextRequest.RequestHeader); !authenticated {
		return &ua.BrowseNextResponse{
			ResponseHeader: responseHeader(browseNextRequest.RequestHeader, ua.StatusBadUserAccessDenied),
		}, nil
	}
	results := make([]*ua.BrowseResult, len(browseNextRequest.ContinuationPoints))
	for i := range browseNextRequest.ContinuationPoints {
		results[i] = &ua.BrowseResult{StatusCode: ua.StatusBadContinuationPointInvalid}
	}
	return &ua.BrowseNextResponse{
		ResponseHeader: responseHeader(browseNextRequest.RequestHeader, ua.StatusOK),
		Results:        results,
	}, nil
}

// createMonitoredItems checks ownership of every requested node and then
// delegates subscription bookkeeping to the library.
func (m *managedServer) createMonitoredItems(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	itemsRequest, ok := request.(*ua.CreateMonitoredItemsRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	sourceID, authenticated := m.identitySource(sc, itemsRequest.RequestHeader)
	namespaceID := m.namespaceID()
	for _, item := range itemsRequest.ItemsToCreate {
		if item.ItemToMonitor == nil {
			return nil, ua.StatusBadInternalError
		}
		owner, ok := nodeSource(item.ItemToMonitor.NodeID, namespaceID)
		if !authenticated || !ok || owner != sourceID {
			results := make([]*ua.MonitoredItemCreateResult, len(itemsRequest.ItemsToCreate))
			for i := range results {
				results[i] = &ua.MonitoredItemCreateResult{StatusCode: ua.StatusBadUserAccessDenied}
			}
			return &ua.CreateMonitoredItemsResponse{ResponseHeader: responseHeader(itemsRequest.RequestHeader, ua.StatusOK), Results: results}, nil
		}
	}
	return m.server.MonitoredItemService.CreateMonitoredItems(sc, request, reqID)
}

// call answers method calls for the caller's own nodes.
func (m *managedServer) call(sc *uasc.SecureChannel, request ua.Request, reqID uint32) (ua.Response, error) {
	callRequest, ok := request.(*ua.CallRequest)
	if !ok {
		return nil, ua.StatusBadInternalError
	}
	sourceID, authenticated := m.identitySource(sc, callRequest.RequestHeader)
	namespaceID := m.namespaceID()
	results := make([]*ua.CallMethodResult, 0, len(callRequest.MethodsToCall))
	for _, method := range callRequest.MethodsToCall {
		if !authenticated {
			results = append(results, &ua.CallMethodResult{StatusCode: ua.StatusBadUserAccessDenied})
			continue
		}
		owner, ok := nodeSource(method.MethodID, namespaceID)
		if !ok || owner != sourceID {
			results = append(results, &ua.CallMethodResult{StatusCode: ua.StatusBadUserAccessDenied})
			continue
		}
		results = append(results, m.invokeMethod(method))
	}
	return &ua.CallResponse{ResponseHeader: responseHeader(callRequest.RequestHeader, ua.StatusOK), Results: results}, nil
}

// invokeMethod validates the arguments and queues one method event.
func (m *managedServer) invokeMethod(method *ua.CallMethodRequest) *ua.CallMethodResult {
	if len(method.InputArguments) != 1 {
		return &ua.CallMethodResult{StatusCode: ua.StatusBadArgumentsMissing}
	}
	payload, ok := method.InputArguments[0].Value().(string)
	if !ok || len(payload) > 64*1024 {
		return &ua.CallMethodResult{StatusCode: ua.StatusBadInvalidArgument}
	}
	m.mu.Lock()
	point := m.findPointLocked(method.MethodID)
	if point == nil || !point.method {
		m.mu.Unlock()
		return &ua.CallMethodResult{StatusCode: ua.StatusBadNodeIDUnknown}
	}
	source := m.sourcesOfPointLocked(method.MethodID)
	if source == nil {
		m.mu.Unlock()
		return &ua.CallMethodResult{StatusCode: ua.StatusBadResourceUnavailable}
	}
	// The declared payload travels as one event; a bad payload is a client
	// error, not a device failure.
	data := map[string]any{"value": payload, "sourceTimestamp": nil, "statusCode": "Good", "good": true}
	event := map[string]any{"resourceRef": "opcua:" + method.MethodID.String(), "data": data, "receivedAt": time.Now().UnixMilli()}
	encoded := mustJSON(event)
	for watcher := range source.watchers {
		if len(watcher.ids) > 0 && !watcher.ids[method.MethodID.String()] {
			continue
		}
		if len(watcher.pending) >= 1000 {
			continue
		}
		watcher.pending = append(watcher.pending, watchEvent{ResourceRef: "opcua:" + method.MethodID.String(), Data: encoded, ReceivedAt: time.Now().UnixMilli()})
		select {
		case watcher.wake <- struct{}{}:
		default:
		}
	}
	m.mu.Unlock()
	return &ua.CallMethodResult{
		StatusCode: ua.StatusOK,
		OutputArguments: []*ua.Variant{
			func() *ua.Variant {
				variant, _ := ua.NewVariant(`{"receipt":"server-accepted","deviceExecuted":false}`)
				return variant
			}(),
		},
	}
}

// Resources reports the declared nodes of one Source-role Source.
func (m *managedServer) Resources(body Request) ([]sourcestream.NativeResource, error) {
	if err := validateManaged(body); err != nil {
		return nil, err
	}
	options := body.Definition.OPCUA
	m.mu.Lock()
	defer m.mu.Unlock()
	installed := m.sources[body.SourceID]
	resources := make([]sourcestream.NativeResource, 0, len(options.ServerNodes))
	for _, node := range options.ServerNodes {
		// serverNodeId is the installed node, or the path the node will get once
		// the Source is registered; a runtime that has not started has no
		// namespace index to promise.
		var serverNodeID any
		if installed != nil && installed.points[node.ID] != nil {
			serverNodeID = installed.points[node.ID].nodeID.String()
		} else if m.namespace != nil {
			serverNodeID = ua.NewStringNodeID(m.namespace.ID(), fmt.Sprintf("source/%d/%s/%s", body.SourceID, body.Definition.CredentialRef, node.ID)).String()
		}
		resources = append(resources, sourcestream.NativeResource{
			ID: "opcua:" + node.ID, Name: node.Name,
			Models: managedModels(node),
			Metadata: map[string]any{
				"nodeClass": nodeClassNumber(node.NodeClass), "dataType": node.DataType,
				"direction": node.Direction, "declared": true, "namespaceUri": "urn:tier0:source-resources",
				"serverNodeId": serverNodeID, "registered": installed != nil, "deviceOnline": nil,
			},
		})
	}
	return resources, nil
}

func managedModels(node sourcestream.OPCUAServerNode) []sourcestream.AccessModel {
	if node.NodeClass == "Method" {
		return []sourcestream.AccessModel{sourcestream.Publish}
	}
	switch node.Direction {
	case "ingress":
		return []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}
	case "egress":
		return []sourcestream.AccessModel{sourcestream.Subscribe, sourcestream.RequestReply}
	default:
		return []sourcestream.AccessModel{sourcestream.Publish, sourcestream.Subscribe, sourcestream.RequestReply}
	}
}

func nodeClassNumber(class string) int {
	if class == "Method" {
		return 4
	}
	return 2
}

// Watch streams what remote clients write to one Source.
func (m *managedServer) Watch(ctx context.Context, body Request, w http.ResponseWriter) error {
	if err := validateManaged(body); err != nil {
		return err
	}
	m.mu.Lock()
	source, err := m.checkedLocked(body)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if len(source.watchers) >= 128 {
		m.mu.Unlock()
		return fail(codeUnavailable)
	}
	ids := map[string]bool{}
	for _, id := range body.Definition.OPCUA.NodeIDs {
		point := source.points[id]
		if point == nil || point.method || point.node.Direction == "egress" {
			m.mu.Unlock()
			return fail(codeResourceScope)
		}
		ids[point.nodeID.String()] = true
	}
	if len(ids) == 0 {
		m.mu.Unlock()
		return fail(codeResourceScope)
	}
	watcher := &managedWatcher{ids: ids, wake: make(chan struct{}, 1)}
	source.watchers[watcher] = struct{}{}
	// Initial values are queued before readiness so a Stream sees the current
	// state without waiting for the device to change.
	for id, point := range source.points {
		if !ids[point.nodeID.String()] {
			continue
		}
		if point.value == nil {
			continue
		}
		event := map[string]any{
			"resourceRef": "opcua:" + point.nodeID.String(),
			"data": map[string]any{
				"value": rawJSONValue(point.value.Value), "sourceTimestamp": wireTime(point.value.SourceTimestamp, point.value.Has(ua.DataValueSourceTimestamp)),
				"statusCode": statusName(point.value.Status), "good": point.value.Status == ua.StatusOK,
			},
			"receivedAt": time.Now().UnixMilli(),
		}
		_ = id
		watcher.pending = append(watcher.pending, watchEvent{ResourceRef: "opcua:" + point.nodeID.String(), Data: mustJSON(event), ReceivedAt: time.Now().UnixMilli()})
	}
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Tier0-Watch-Ready", "1")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	defer func() {
		m.mu.Lock()
		if source := m.sources[body.SourceID]; source != nil {
			delete(source.watchers, watcher)
		}
		m.mu.Unlock()
	}()
	for {
		m.mu.Lock()
		var next *watchEvent
		if len(watcher.pending) > 0 {
			event := watcher.pending[0]
			watcher.pending = watcher.pending[1:]
			next = &event
		}
		m.mu.Unlock()
		if next != nil {
			line, err := mustJSON(next), error(nil)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s\n", line); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-watcher.wake:
		}
	}
}

// Invoke reads or updates one managed node on Backend's request.
// checkedLocked verifies the caller against the installed Source. A missing,
// expired or mismatched Source is reported the same way so a caller cannot tell
// whether a Source ID is registered.
func (m *managedServer) checkedLocked(body Request) (*managedSource, error) {
	source := m.sources[body.SourceID]
	if source == nil || time.Now().After(source.expiresAt) {
		return nil, fail(codeCredentialInvalid)
	}
	if source.definition.CredentialRef != body.Definition.CredentialRef || source.credential.Username != body.Credential.Username {
		return nil, fail(codeCredentialInvalid)
	}
	expected := sha256.Sum256([]byte(source.credential.Secret))
	actual := sha256.Sum256([]byte(body.Credential.Secret))
	if subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
		return nil, fail(codeCredentialInvalid)
	}
	return source, nil
}

func (m *managedServer) Invoke(body Request) (json.RawMessage, error) {
	if err := validateManaged(body); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(body.ResourceRef, "opcua:") {
		return nil, fail(codeResourceScope)
	}
	id := strings.TrimPrefix(body.ResourceRef, "opcua:")
	input := decodeManagedInput(body.Input)
	m.mu.Lock()
	source, err := m.checkedLocked(body)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if body.Definition.OPCUA.NodeIDs != nil {
		allowed := false
		for _, declared := range body.Definition.OPCUA.NodeIDs {
			if declared == id {
				allowed = true
				break
			}
		}
		if !allowed {
			m.mu.Unlock()
			return nil, fail(codeResourceScope)
		}
	}
	point := source.points[id]
	if point == nil || point.method {
		m.mu.Unlock()
		return nil, fail(codeResourceScope)
	}
	switch input.operation {
	case "read":
		if point.value == nil {
			m.mu.Unlock()
			return nil, fail(codeNoSample)
		}
		value := point.value
		m.mu.Unlock()
		return mustJSON(map[string]any{
			"value": rawJSONValue(value.Value), "sourceTimestamp": wireTime(value.SourceTimestamp, true),
			"statusCode": statusName(value.Status), "receipt": "server-value-read", "deviceExecuted": false,
		}), nil
	case "write":
		if point.node.Direction == "ingress" {
			m.mu.Unlock()
			return nil, fail(codeResourceScope)
		}
		variant, err := variantForNode(point.node.DataType, input.value)
		if err != nil {
			m.mu.Unlock()
			return nil, fail(codeProtocolFailed)
		}
		now := time.Now()
		point.value = &ua.DataValue{EncodingMask: ua.DataValueValue | ua.DataValueStatusCode | ua.DataValueSourceTimestamp,
			Value: variant, Status: ua.StatusOK, SourceTimestamp: now}
		point.updatedAt = now
		if m.server != nil {
			m.server.ChangeNotification(point.nodeID)
		}
		m.mu.Unlock()
		return mustJSON(map[string]any{"receipt": "server-value-updated", "statusCode": "Good", "deviceExecuted": false}), nil
	default:
		m.mu.Unlock()
		return nil, fail(codeProtocolFailed)
	}
}

// managedInvokeInput is the operation payload of a managed invoke.
type managedInvokeInput struct {
	operation string
	value     any
}

func decodeManagedInput(input any) managedInvokeInput {
	object, ok := input.(map[string]any)
	if !ok {
		return managedInvokeInput{operation: "read"}
	}
	operation, _ := object["operation"].(string)
	if operation == "" {
		operation = "read"
	}
	return managedInvokeInput{operation: operation, value: object["value"]}
}

// Close shuts the listener down and releases every Source.
func (m *managedServer) Close() error {
	m.stopOnce.Do(func() { close(m.stop) })
	m.mu.Lock()
	m.closed = true
	for id := range m.sources {
		m.removeSourceLocked(id)
	}
	library := m.server
	m.server = nil
	m.started = false
	m.mu.Unlock()
	if library != nil {
		return library.Close()
	}
	return nil
}
