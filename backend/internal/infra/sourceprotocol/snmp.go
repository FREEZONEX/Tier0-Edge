package sourceprotocol

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"
	snmpvalue "backend/internal/industrialread/snmp"
	"backend/internal/sourceresource"

	"github.com/gosnmp/gosnmp"
)

const snmpBatchSize = 16

type snmpHandler struct {
	mu       sync.Mutex
	sessions map[int64]*snmpSession
	closed   bool
}

type snmpSession struct {
	key       [sha256.Size]byte
	ctx       context.Context
	cancel    context.CancelFunc
	busy      chan struct{}
	client    *gosnmp.GoSNMP
	users     int
	idle      *time.Timer
	expiresAt time.Time
}

func NewSNMPHandler() FieldbusHandler {
	return &snmpHandler{sessions: make(map[int64]*snmpSession)}
}

func (h *snmpHandler) Protocol() sourcestream.Protocol { return sourcestream.SNMP }

func (h *snmpHandler) Release(id int64) {
	h.mu.Lock()
	session := h.sessions[id]
	delete(h.sessions, id)
	if session != nil && session.idle != nil {
		session.idle.Stop()
	}
	h.mu.Unlock()
	if session != nil {
		session.close()
	}
}

func (h *snmpHandler) Close() {
	h.mu.Lock()
	sessions := h.sessions
	h.sessions = nil
	h.closed = true
	for _, session := range sessions {
		if session.idle != nil {
			session.idle.Stop()
		}
	}
	h.mu.Unlock()
	for _, session := range sessions {
		session.cancel()
	}
	for _, session := range sessions {
		session.close()
	}
}

func (s *snmpSession) close() {
	s.cancel()
	s.busy <- struct{}{}
	defer func() { <-s.busy }()
	_ = s.client.Close()
}

func (h *snmpHandler) acquire(request wireRequest) (*snmpSession, error) {
	if err := request.Definition.Validate(); err != nil {
		return nil, wireFailure(wireProtocolFailed, nil)
	}
	credential := request.Credential
	if !sourcestream.ValidSNMPCredential(credential) {
		return nil, wireFailure(wireCredentialInvalid, nil)
	}
	d := request.Definition
	endpoint, _ := url.Parse(d.Endpoint)
	port := uint64(161)
	if endpoint.Port() != "" {
		port, _ = strconv.ParseUint(endpoint.Port(), 10, 16)
	}
	values := credential.Values
	rawKey, _ := json.Marshal([]any{d.Endpoint, d.SNMP.AuthProtocol, d.FieldbusTimeoutMs, values})
	key := sha256.Sum256(rawKey)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, wireFailure(wireUnavailable, nil)
	}
	old := h.sessions[request.SourceID]
	if old == nil && len(h.sessions) >= sourcePoolLimit {
		h.mu.Unlock()
		return nil, wireFailure(wireUnavailable, nil)
	}
	if old != nil && old.key == key {
		old.users++
		if old.idle != nil {
			old.idle.Stop()
		}
		h.mu.Unlock()
		return old, nil
	}
	auth := gosnmp.SHA256
	if d.SNMP.AuthProtocol == "sha1" {
		auth = gosnmp.SHA
	}
	ctx, cancel := context.WithCancel(context.Background())
	session := &snmpSession{key: key, ctx: ctx, cancel: cancel, users: 1, busy: make(chan struct{}, 1), client: &gosnmp.GoSNMP{
		Target: endpoint.Hostname(), Port: uint16(port), Transport: "udp", Version: gosnmp.Version3,
		Timeout: d.FieldbusTimeout(3 * time.Second), MaxOids: snmpBatchSize, MsgFlags: gosnmp.AuthPriv, SecurityModel: gosnmp.UserSecurityModel,
		SecurityParameters: &gosnmp.UsmSecurityParameters{
			UserName: values["username"], AuthenticationProtocol: auth, AuthenticationPassphrase: values["authPassphrase"],
			PrivacyProtocol: gosnmp.AES, PrivacyPassphrase: values["privPassphrase"],
		},
	}}
	h.sessions[request.SourceID] = session
	if old != nil && old.idle != nil {
		old.idle.Stop()
	}
	h.mu.Unlock()
	if old != nil {
		old.close()
	}
	return session, nil
}

func (h *snmpHandler) get(ctx context.Context, request wireRequest, oids []string) (map[string]any, error) {
	return h.exchange(ctx, request, oids, nil)
}
func (h *snmpHandler) exchange(ctx context.Context, request wireRequest, oids []string, set *gosnmp.SnmpPDU) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, snmpWireError(err)
	}
	session, err := h.acquire(request)
	if err != nil {
		return nil, err
	}
	defer h.releaseIdle(request.SourceID, session)
	return session.exchange(ctx, oids, set)
}

func (h *snmpHandler) releaseIdle(id int64, session *snmpSession) {
	h.mu.Lock()
	defer h.mu.Unlock()
	session.users--
	if h.sessions[id] != session || session.users != 0 {
		return
	}
	session.expiresAt = time.Now().Add(sourcePoolIdle)
	session.idle = time.AfterFunc(sourcePoolIdle, func() {
		h.mu.Lock()
		if h.sessions[id] != session || session.users != 0 || time.Now().Before(session.expiresAt) {
			h.mu.Unlock()
			return
		}
		delete(h.sessions, id)
		h.mu.Unlock()
		session.close()
	})
}

func (s *snmpSession) exchange(ctx context.Context, oids []string, set *gosnmp.SnmpPDU) (map[string]any, error) {
	select {
	case <-ctx.Done():
		return nil, snmpWireError(ctx.Err())
	case <-s.ctx.Done():
		return nil, snmpWireError(s.ctx.Err())
	case s.busy <- struct{}{}:
	}
	defer func() { <-s.busy }()
	if err := s.ctx.Err(); err != nil {
		return nil, snmpWireError(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	s.client.Context = ctx
	if s.client.Conn == nil {
		security := s.client.SecurityParameters.(*gosnmp.UsmSecurityParameters)
		s.client.ContextEngineID = ""
		s.client.SecurityParameters = &gosnmp.UsmSecurityParameters{
			UserName: security.UserName, AuthenticationProtocol: security.AuthenticationProtocol,
			AuthenticationPassphrase: security.AuthenticationPassphrase, PrivacyProtocol: security.PrivacyProtocol,
			PrivacyPassphrase: security.PrivacyPassphrase,
		}
		if err := s.client.Connect(); err != nil {
			return nil, snmpWireError(err)
		}
	}
	conn := s.client.Conn
	interrupted := make(chan struct{})
	interrupt := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		close(interrupted)
	})
	defer func() {
		if !interrupt() {
			<-interrupted
			_ = s.client.Close()
		}
	}()
	values := make(map[string]any, len(oids))
	for batch := range slices.Chunk(oids, snmpBatchSize) {
		var response *gosnmp.SnmpPacket
		var err error
		if set == nil {
			response, err = s.client.Get(batch)
		} else {
			// A lost response must not replay a SET that may already have taken effect.
			retries := s.client.Retries
			s.client.Retries = 0
			response, err = s.client.Set([]gosnmp.SnmpPDU{*set})
			s.client.Retries = retries
		}
		if err != nil {
			_ = s.client.Close()
			return nil, snmpWireError(err)
		}
		if response == nil {
			return nil, wireFailure(wireProtocolFailed, nil)
		}
		if response.Error == gosnmp.AuthorizationError || response.Error == gosnmp.NoAccess {
			return nil, wireFailure(wireCredentialInvalid, nil)
		}
		if response.Version != gosnmp.Version3 || response.MsgFlags&gosnmp.AuthPriv != gosnmp.AuthPriv ||
			response.Error != gosnmp.NoError || len(response.Variables) != len(batch) {
			return nil, wireFailure(wireProtocolFailed, nil)
		}
		for i, pdu := range response.Variables {
			name, ok := sourceresource.SNMPOID(pdu.Name)
			if !ok || batch[i] != name || set != nil && pdu.Type != set.Type {
				return nil, wireFailure(wireProtocolFailed, nil)
			}
			if value, ok := snmpValue(pdu); ok {
				values[name] = value
			}
		}
	}
	return values, nil
}

func snmpWireError(err error) error {
	switch {
	case errors.Is(err, gosnmp.ErrUnknownUsername), errors.Is(err, gosnmp.ErrWrongDigest), errors.Is(err, gosnmp.ErrDecryption),
		errors.Is(err, gosnmp.ErrUnknownSecurityLevel), strings.Contains(err.Error(), "message is not authenticated but user "),
		strings.Contains(err.Error(), "incoming packet is not authentic"):
		return wireFailure(wireCredentialInvalid, nil)
	default:
		var networkError net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &networkError) && networkError.Timeout()) || strings.Contains(err.Error(), "request timeout") {
			return wireFailure(wireUnavailable, sourcestream.WithNativeError(sourcestream.ErrUnavailable, &sourcestream.NativeErrorDetail{Code: "SNMPTimeout", Message: "SNMPv3 device did not respond before the timeout"}))
		}
		if networkError != nil || errors.Is(err, context.Canceled) {
			return wireFailure(wireUnavailable, nil)
		}
		return wireFailure(wireProtocolFailed, nil)
	}
}

func snmpValue(pdu gosnmp.SnmpPDU) (any, bool) {
	switch pdu.Type {
	case gosnmp.Integer, gosnmp.Counter32, gosnmp.Gauge32, gosnmp.TimeTicks, gosnmp.Uinteger32,
		gosnmp.IPAddress, gosnmp.ObjectIdentifier:
		return pdu.Value, true
	case gosnmp.OpaqueFloat:
		value, ok := pdu.Value.(float32)
		return value, ok && !math.IsNaN(float64(value)) && !math.IsInf(float64(value), 0)
	case gosnmp.OpaqueDouble:
		value, ok := pdu.Value.(float64)
		return value, ok && !math.IsNaN(value) && !math.IsInf(value, 0)
	case gosnmp.Counter64:
		value, ok := pdu.Value.(uint64)
		return strconv.FormatUint(value, 10), ok
	case gosnmp.OctetString:
		if value, ok := pdu.Value.([]byte); ok && utf8.Valid(value) {
			return string(value), true
		}
		return pdu.Value, true
	default:
		return nil, false
	}
}

func (h *snmpHandler) Probe(ctx context.Context, request wireRequest) error {
	if request.Definition.SNMP == nil && len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.SNMP}).Probe(ctx, request)
	}
	if request.Definition.SNMP == nil {
		return wireFailure(wireProtocolFailed, nil)
	}
	oid := ".1.3.6.1.2.1.1.3.0"
	if points := request.Definition.SNMP.Points; len(points) > 0 {
		oid, _ = sourceresource.SNMPOID(points[0].OID)
	}
	_, err := h.get(ctx, request, []string{oid})
	return err
}

func (h *snmpHandler) Discover(ctx context.Context, request wireRequest) ([]sourcestream.NativeResource, error) {
	if request.Definition.SNMP == nil && len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.SNMP}).Discover(ctx, request)
	}
	if err := request.Definition.Validate(); err != nil {
		return nil, wireFailure(wireProtocolFailed, nil)
	}
	points := request.Definition.SNMP.Points
	resources := make([]sourcestream.NativeResource, 0, len(points))
	for _, point := range points {
		resources = append(resources, point.NativeResource())
	}
	return resources, nil
}

func (h *snmpHandler) Invoke(ctx context.Context, request wireRequest, reference string, input any) (any, error) {
	if request.Definition.SNMP == nil && len(request.Definition.Industrial) != 0 {
		return (industrialHandler{sourcestream.SNMP}).Invoke(ctx, request, reference, input)
	}
	operation, ok := input.(map[string]any)
	if ok && operation["operation"] == "write" && len(operation) == 2 && request.Definition.SNMP != nil {
		value, exists := operation["value"]
		if !exists || value == nil {
			return nil, wireFailure(wireProtocolFailed, nil)
		}
		for _, point := range request.Definition.SNMP.Points {
			if reference != "snmp:"+point.ID || point.WriteType == "" {
				continue
			}
			oid, ok := sourceresource.SNMPOID(point.OID)
			if !ok {
				return nil, wireFailure(wireProtocolFailed, nil)
			}
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			pdu, err := snmpvalue.SetValue(oid, point.WriteType, raw)
			if err != nil {
				return nil, err
			}
			values, err := h.exchange(ctx, request, []string{oid}, &pdu)
			if err != nil {
				return nil, err
			}
			actual, ok := values[oid]
			if !ok {
				return nil, snmpMissingPoint()
			}
			return map[string]any{"resourceRef": reference, "value": actual}, nil
		}
		return nil, snmpMissingPoint()
	}
	if !ok || operation["operation"] != "read" || len(operation) != 1 {
		return nil, wireFailure(wireProtocolFailed, nil)
	}
	values, err := h.poll(ctx, request, []sourcestream.NativeResource{{ID: reference}})
	if err != nil {
		return nil, err
	}
	value, exists := values[reference]
	if !exists {
		return nil, snmpMissingPoint()
	}
	return value, nil
}

func snmpMissingPoint() error {
	return wireFailure(wireProtocolFailed, sourcestream.WithNativeError(sourcestream.ErrUnavailable, &sourcestream.NativeErrorDetail{Code: "SNMPNoSuchObject", Message: "SNMPv3 device did not return a value for the requested OID"}))
}

func (h *snmpHandler) poll(ctx context.Context, request wireRequest, resources []sourcestream.NativeResource) (map[string]any, error) {
	if request.Definition.SNMP == nil {
		return nil, wireFailure(wireProtocolFailed, nil)
	}
	byID := make(map[string]string, len(request.Definition.SNMP.Points))
	for _, point := range request.Definition.SNMP.Points {
		byID["snmp:"+point.ID], _ = sourceresource.SNMPOID(point.OID)
	}
	oids := make([]string, 0, len(resources))
	seen := make(map[string]bool, len(resources))
	for _, resource := range resources {
		oid := byID[resource.ID]
		if oid == "" {
			return nil, wireFailure(wireProtocolFailed, nil)
		}
		if !seen[oid] {
			oids = append(oids, oid)
			seen[oid] = true
		}
	}
	values, err := h.get(ctx, request, oids)
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, snmpMissingPoint()
	}
	byRef := make(map[string]any, len(resources))
	for _, resource := range resources {
		if value, ok := values[byID[resource.ID]]; ok {
			byRef[resource.ID] = value
		}
	}
	return byRef, nil
}
