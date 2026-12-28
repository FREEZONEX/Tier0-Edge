package sourcestream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/infra/edgesql"
	"backend/internal/infra/loglimit"
	"backend/internal/repo"
)

var (
	sourceHealthClaimLog       = loglimit.New("source_stream.health_claim")
	sourceHealthObservationLog = loglimit.New("source_stream.health_observation")
)

type freshSourceProbeKey struct{}
type freshSourceProbePointKey struct{}

// Fleet preflight must check the current device trust and identity, rather
// than borrowing a Source session established before either one changed.
func WithFreshSourceProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, freshSourceProbeKey{}, true)
}

func FreshSourceProbe(ctx context.Context) bool {
	fresh, _ := ctx.Value(freshSourceProbeKey{}).(bool)
	return fresh
}

func FreshSourceProbePoint(ctx context.Context) string {
	ref, _ := ctx.Value(freshSourceProbePointKey{}).(string)
	return ref
}

// CheckOPCUAPoint verifies the rollout's selected Value with the current
// credentials and trust without recording a Source-wide health observation.
func (s *Service) CheckOPCUAPoint(ctx context.Context, id int64, ref string, timeoutMs int) (sourcehealth.Result, error) {
	if timeoutMs < 100 || timeoutMs > 10000 {
		return sourcehealth.Result{}, invalid("timeoutMs", "outOfRange")
	}
	started := time.Now()
	bounded, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	def, credential, revision, err := s.connection(bounded, id, nil)
	if sourceCredentialUnavailable(err) {
		return sourcehealth.New(sourcehealth.Data, "authentication", started, sourceAuthenticationFailure(err)), nil
	}
	if err != nil {
		return sourcehealth.Result{}, err
	}
	if def.Protocol != OPCUA || def.ConnectionRole() != ClientRole {
		return sourcehealth.Result{}, invalid("resourceRef", "unsupportedCapability")
	}
	if !allowsOPCUAPoint(def, ref) {
		failure := sourcehealth.Fail("pointRead", "SOURCE_POINT_READ_FAILED", "The selected OPC UA point is outside the Source scope", nil)
		return sourcehealth.New(sourcehealth.Data, "pointRead", started, failure), nil
	}
	connection := def.Connection()
	connection.OPCUA.NodeIDs = []string{strings.TrimPrefix(ref, "opcua:")}
	bounded = context.WithValue(WithFreshSourceProbe(bounded), freshSourceProbePointKey{}, ref)
	_, err = s.checkConnection(bounded, id, connection, credential)
	if err != nil && bounded.Err() != nil {
		err = bounded.Err()
	}
	switch {
	case sourceCredentialUnavailable(err):
		err = sourceAuthenticationFailure(err)
	case errors.Is(err, ErrPreviewNodeRead):
		if diagnostic := NativeErrorInfo(err); diagnostic != nil && (diagnostic.Code == "BadUserAccessDenied" || diagnostic.Code == "BadNotReadable") {
			err = sourcehealth.Fail("pointRead", "SOURCE_POINT_READ_DENIED", "The device denied reading the selected OPC UA point", err)
		} else {
			err = sourcehealth.Fail("pointRead", "SOURCE_POINT_READ_FAILED", "The selected OPC UA point could not be read", err)
		}
	default:
		err = opcuaHealthFailure(err)
	}
	result := sourcehealth.New(sourcehealth.Data, "pointRead", started, err)
	if err == nil {
		// A successful point read also proves that the Source connection works.
		// Deployment admission uses this connection health, while the selected
		// point result remains a rollout-only observation.
		connection := sourcehealth.New(sourcehealth.Connection, "protocol", time.Now(), nil)
		connection.LatencyMs = result.LatencyMs
		observed, finish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer finish()
		if saveErr := repo.NewSourceStreamRepo(observed).ObserveSourceCheck(observed, id, revision, connection); saveErr != nil {
			return sourcehealth.Result{}, saveErr
		}
		result.Message = "The selected OPC UA point was read successfully"
	}
	return result, nil
}

func sourceCredentialUnavailable(err error) bool {
	return errors.Is(err, ErrCredential) || errors.Is(err, ErrCredentialKey) || errors.Is(err, ErrOAuthRequired)
}

func blockedSourceAddress(ip netip.Addr, cause error) error {
	message := "The outbound address policy blocks this Source destination. Check the configured endpoint."
	if ip.Unmap().IsLoopback() {
		message = "The outbound address policy blocks loopback destinations. Collect the data on the host and send it to an ingress."
	}
	return sourcehealth.Fail("configuration", "SOURCE_ADDRESS_BLOCKED", message, cause)
}

func sourceAuthenticationFailure(err error) error {
	return sourcehealth.Fail("authentication", "SOURCE_AUTH_FAILED", "Source credentials are unavailable or were rejected", err)
}

// CheckSource 分开记录连接与数据验证；失败检查也是一个完整的诊断结果。
func (s *Service) CheckSource(ctx context.Context, id int64, mode string, timeoutMs int) (sourcehealth.Result, error) {
	if mode == "" {
		mode = sourcehealth.Connection
	}
	if mode != sourcehealth.Connection && mode != sourcehealth.Data {
		return sourcehealth.Result{}, invalid("mode", "connectionOrDataRequired")
	}
	if timeoutMs < 100 || timeoutMs > 10000 {
		return sourcehealth.Result{}, invalid("timeoutMs", "outOfRange")
	}
	started := time.Now()
	def, credential, revision, err := s.connection(ctx, id, nil)
	if err != nil {
		if sourceCredentialUnavailable(err) {
			result := sourcehealth.New(mode, "authentication", started, credentialCheckFailure(err))
			return recordSourceCheck(ctx, id, revision, result)
		}
		return sourcehealth.Result{}, err
	}
	if mode == sourcehealth.Connection && def.ConnectionCheckTimeoutMs > 0 {
		timeoutMs = min(timeoutMs, def.ConnectionCheckTimeoutMs)
	}
	bounded, cancel := context.WithTimeout(ctx, time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	stage := "connect"
	if mode == sourcehealth.Connection {
		stage, err = s.checkConnection(bounded, id, def, credential)
	} else {
		stage = "validation"
		if def.Protocol == FileRead {
			stage = "download"
		}
		if def.connectionOnlySQL() {
			err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Test the query in its Stream", nil)
		} else if potentiallyWritingSQL(def) {
			err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Automatic validation cannot execute potentially writing SQL queries", nil)
		} else if def.Protocol.UsesIndustrialAcquisition() || def.Protocol == MQTT || def.Protocol == USBHID || def.Protocol == TCP || def.Protocol == RTSP || def.ConnectionRole() == ServerRole {
			err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Use a bounded Stream sample test to validate event or listener data", nil)
		} else if (def.S7 != nil && len(def.S7.Points) == 0) || (def.BACnet != nil && len(def.BACnet.Points) == 0) ||
			(def.KNX != nil && len(def.KNX.Points) == 0) {
			err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Configure a readable point or test the point in its Stream", nil)
		} else if def.KNX != nil {
			// The native KNX probe only opens a tunnel. Verify a real group read.
			if s.runtime == nil {
				err = ErrUnavailable
			} else {
				_, err = s.runtime.Invoke(bounded, id, def.Connection(), credential, "knx:"+def.KNX.Points[0].ID, map[string]any{"operation": "read"})
			}
		} else if def.Protocol == ModbusTCP {
			if def.Modbus == nil || len(def.Modbus.Ranges) == 0 {
				err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Configure a readable Modbus range or use a bounded Stream sample test", nil)
			} else {
				row, e := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
				err = e
				if err == nil {
					for _, selected := range def.Modbus.Ranges {
						// ReadReference resolves station and access from the saved Source.
						selected.UnitID, selected.Writable = nil, nil
						_, err = s.ReadReference(bounded, id, row.ConfigRevision, selected, timeoutMs)
						if err != nil {
							break
						}
					}
				}
			}
		} else if def.Protocol == SNMP && def.SNMP != nil {
			if len(def.SNMP.Points) == 0 {
				err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Configure an SNMP OID point to validate data", nil)
			} else {
				row, e := repo.NewSourceStreamRepo(bounded).Source(bounded, id)
				err = e
				if err == nil {
					for _, point := range def.SNMP.Points {
						_, err = s.EdgeResourceRead(bounded, id, row.ConfigRevision, point.NativeResource().ID, EdgeResourceReadParams{}, timeoutMs)
						if err != nil {
							break
						}
					}
				}
			}
		} else if def.Protocol == OPCUA {
			if def.OPCUA == nil || len(def.OPCUA.NodeIDs) == 0 {
				err = sourcehealth.Fail("validation", "SOURCE_DATA_CHECK_UNSUPPORTED", "Configure readable OPC UA nodes or use a bounded Stream sample test", nil)
			} else {
				row, e := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
				err = e
				limit := 1
				if err == nil {
					for index, node := range def.OPCUA.NodeIDs {
						var page any
						page, err = s.EdgeResourceRead(bounded, id, row.ConfigRevision, "opcua:"+node, EdgeResourceReadParams{Limit: &limit}, timeoutMs)
						if err == nil {
							err = checkOPCUADataQuality(page, index+1)
						}
						if err != nil {
							break
						}
					}
				}
			}
		} else if def.Protocol == FileRead || def.Protocol == EdgeSQL {
			row, e := repo.NewSourceStreamRepo(ctx).Source(ctx, id)
			err = e
			if err == nil {
				for _, resource := range declaredResources(def, row) {
					_, err = s.extendedPage(bounded, row, def, resource.ResourceRef, "", 1, 0, timeoutMs, true)
					if err != nil {
						break
					}
				}
			}
		} else {
			_, err = s.probeData(bounded, id, nil, timeoutMs)
		}
	}
	if err != nil && def.Protocol == OPCUA && def.ConnectionRole() == ClientRole {
		if FreshSourceProbe(ctx) {
			err = opcuaHealthFailure(err)
		} else {
			err = opcuaCheckFailure(err)
		}
	}
	if err != nil && def.Protocol == SNMP {
		if native := NativeErrorInfo(err); native != nil {
			switch native.Code {
			case "SNMPTimeout":
				err = sourcehealth.Fail("connect", "SOURCE_TIMEOUT", "The SNMPv3 device did not respond within the timeout", err)
			case "SNMPNoSuchObject":
				err = sourcehealth.Fail("validation", "SOURCE_NODE_READ_FAILED", "The SNMPv3 device did not return a value for the configured OID", err)
			}
		}
	}
	if err != nil && bounded.Err() != nil {
		var failure *sourcehealth.Failure
		if !errors.As(err, &failure) {
			err = bounded.Err()
		}
	}
	var validation *ValidationError
	if sourceCredentialUnavailable(err) {
		err = credentialCheckFailure(err)
	} else if errors.As(err, &validation) {
		code, message := "SOURCE_DATA_INVALID", "Source data validation failed: "+sourcehealth.SafeCode(validation.Code)
		switch validation.Code {
		case "standaloneSQLiteRequired":
			code, message = "SOURCE_FILE_FORMAT_INVALID", "Expected a standalone SQLite snapshot"
		case "corruptSnapshot":
			code, message = "SOURCE_SNAPSHOT_CORRUPT", "SQLite snapshot integrity validation failed"
		case "ordinaryTableRequired":
			code, message = "SOURCE_TABLE_MISSING", "Configured SQLite table is missing or is not an ordinary table"
		case "ambiguousBusinessKey":
			code, message = "SOURCE_KEY_INVALID", "Configured table business keys are empty, invalid or duplicated"
		case "tooLarge":
			code, message = "SOURCE_FILE_TOO_LARGE", "Snapshot exceeds the allowed file size"
		case "sizeMismatch":
			code, message = "SOURCE_FILE_INCOMPLETE", "Snapshot download size does not match the declared size"
		case "unsupportedCapability":
			code, message = "SOURCE_DATA_CHECK_UNSUPPORTED", "This configured resource does not support a bounded read-only data check"
		}
		err = sourcehealth.Fail("validation", code, message, err)
	}
	if edgesql.DiagnosticCode(err) != "" {
		if diagnostic := SourceReadDiagnostic(err); diagnostic != nil {
			healthStage := diagnostic.Stage
			switch diagnostic.Code {
			case "SOURCE_DNS_FAILED":
				healthStage = "dns"
			case "SOURCE_TLS_FAILED":
				healthStage = "tls"
			}
			err = sourcehealth.Fail(healthStage, diagnostic.Code, diagnostic.Message, err)
		}
	}
	result := sourcehealth.New(mode, stage, started, err)
	if err == nil && mode == sourcehealth.Connection {
		switch stage {
		case "connect":
			result.Message = "TCP port reached. Authentication and data access were not tested."
		case "tls":
			result.Message = "TLS handshake succeeded. API authorization and data access were not tested."
		case "udp":
			result.Message = "Local UDP transport ready. Device response has not been verified."
		case "protocol":
			if def.Protocol == MQTT && def.ConnectionRole() == ServerRole {
				result.Message = "The internal MQTT broker handshake succeeded. External device connections and topic permissions were not tested."
			} else if def.Protocol == MQTT {
				result.Message = "MQTT CONNECT/CONNACK completed. Topic subscription authorization was not tested."
			}
		}
	}
	return recordSourceCheck(ctx, id, revision, result)
}

// Use the revision that supplied the credentials, including when opening them
// failed. A concurrent rotation must invalidate the observation.
func recordSourceCheck(ctx context.Context, id, revision int64, result sourcehealth.Result) (sourcehealth.Result, error) {
	if ctx.Err() != nil {
		return result, nil
	}
	observed, finish := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer finish()
	if err := repo.NewSourceStreamRepo(observed).ObserveSourceCheck(observed, id, revision, result); err != nil {
		return sourcehealth.Result{}, err
	}
	return result, nil
}

func checkOPCUADataQuality(page any, position int) error {
	result, _ := page.(map[string]any)
	items, _ := result["items"].([]any)
	if len(items) == 1 {
		value, _ := items[0].(map[string]any)
		if good, ok := value["good"].(bool); ok {
			if !good {
				return sourcehealth.Fail("pointRead", "SOURCE_POINT_BAD_QUALITY",
					fmt.Sprintf("Configured OPC UA point %d returned non-Good quality. Read that point to inspect its status code.", position), nil)
			}
			if value["value"] != nil {
				return nil
			}
		}
	}
	return sourcehealth.Fail("pointRead", "SOURCE_POINT_READ_FAILED",
		fmt.Sprintf("Configured OPC UA point %d did not return a usable value and quality.", position), nil)
}

// Only known OPC UA status codes become public health reasons. The sidecar's
// diagnostic message can contain endpoint or identity details and stays local.
func opcuaHealthFailure(err error) error {
	if err == nil {
		return nil
	}
	diagnostic := NativeErrorInfo(err)
	if diagnostic == nil {
		return err
	}
	switch diagnostic.Code {
	case "BadCertificateUntrusted":
		return sourcehealth.Fail("tls", "SOURCE_CERT_UNTRUSTED", "The device certificate is not trusted by this Source", err)
	case "BadCertificateInvalid", "BadCertificateTimeInvalid", "BadCertificateHostNameInvalid",
		"BadCertificateUriInvalid", "BadCertificateRevoked", "BadCertificateRevocationUnknown",
		"BadCertificateIssuerRevocationUnknown", "BadSecurityChecksFailed":
		return sourcehealth.Fail("tls", "SOURCE_TLS_FAILED", "The device certificate or secure channel could not be verified", err)
	case "BadUserAccessDenied", "BadIdentityTokenRejected", "BadIdentityTokenInvalid", "BadUserSignatureInvalid", "OPCUA_ANONYMOUS_TOKEN_UNAVAILABLE":
		return sourceAuthenticationFailure(err)
	default:
		return err
	}
}

func credentialCheckFailure(err error) error {
	var validation *ValidationError
	if errors.As(err, &validation) {
		if key, ok := strings.CutPrefix(validation.Field, "credentials.values."); ok && tlsValueKey(key) {
			message := "Check that the stored trust certificate and client certificate/key pair are valid PEM files."
			if validation.Code == "outsideValidity" {
				message = "The stored certificate is expired or not yet valid. Check its validity dates and the node clock."
			}
			return sourcehealth.Fail("tls", "SOURCE_CERTIFICATE_INVALID", message, err)
		}
	}
	return sourcehealth.Fail("authentication", "SOURCE_AUTH_FAILED", "Source credentials are unavailable or were rejected", err)
}

// Health messages are persisted and shared. Only expose recognized protocol
// status identifiers, never the driver's text, endpoint, or credentials.
func opcuaCheckFailure(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return sourcehealth.Fail("protocol", "SOURCE_TIMEOUT", "The OPC UA check timed out. Verify endpoint reachability and server responsiveness from this node.", err)
	}
	if errors.Is(err, ErrUnavailable) {
		return sourcehealth.Fail("runtime", "SOURCE_RUNTIME_UNAVAILABLE", "The OPC UA adapter is unavailable. Check the adapter service on this node.", err)
	}
	stage, code, message := "connect", "SOURCE_DEVICE_CONNECT_FAILED", "The OPC UA connection failed. Check the endpoint, security mode, policy and certificate trust."
	if errors.Is(err, ErrDeviceSession) {
		stage, code, message = "session", "SOURCE_DEVICE_SESSION_FAILED", "The OPC UA server did not establish a session. Check the configured user identity and server security settings."
	} else if !errors.Is(err, ErrDeviceConnect) {
		return err
	}
	var native interface{ SourceError() (string, string) }
	if errors.As(err, &native) {
		status, _ := native.SourceError()
		switch status {
		case "BadIdentityTokenInvalid", "BadIdentityTokenRejected", "BadUserAccessDenied":
			stage, code, message = "authentication", "SOURCE_AUTH_FAILED", "The OPC UA server rejected the user identity. Check the authentication method, credentials and account access."
		case "BadCertificateUntrusted":
			code, message = "SOURCE_CERTIFICATE_INVALID", "OPC UA certificate verification failed. Check certificate validity, identity and trust on both peers."
			if errors.Is(err, ErrOPCUAClientCertificateUntrusted) {
				code, message = "SOURCE_OPCUA_CLIENT_CERT_UNTRUSTED", "The OPC UA device does not trust the Tier0 client certificate. Add it to the device's OPC UA trust list and retry."
			}
		case "BadCertificateInvalid", "BadCertificateTimeInvalid", "BadCertificateIssuerTimeInvalid",
			"BadCertificateHostNameInvalid", "BadCertificateUriInvalid", "BadCertificateUseNotAllowed", "BadCertificateIssuerUseNotAllowed",
			"BadCertificateRevoked", "BadCertificateIssuerRevoked", "BadCertificateRevocationUnknown", "BadCertificateIssuerRevocationUnknown", "BadCertificateChainIncomplete":
			code, message = "SOURCE_CERTIFICATE_INVALID", "OPC UA certificate verification failed. Check certificate validity, identity and trust on both peers."
		case "BadSecurityModeRejected", "BadSecurityPolicyRejected", "BadSecurityChecksFailed":
			code, message = "SOURCE_SECURITY_NEGOTIATION_FAILED", "OPC UA security negotiation failed. Check the endpoint's security mode, policy and certificate trust."
		case "ECONNREFUSED":
			stage, code, message = "connect", "SOURCE_CONNECTION_REFUSED", "The OPC UA endpoint refused the connection. Check the server listener and port."
		case "EHOSTUNREACH", "ENETUNREACH":
			code, message = "SOURCE_NETWORK_UNREACHABLE", "The OPC UA endpoint is unreachable. Check the network route from this node to the server."
		case "ECONNRESET":
			code, message = "SOURCE_CONNECTION_RESET", "The OPC UA connection was reset. Check the server listener and network path from this node."
		case "ENOTFOUND", "EAI_AGAIN":
			stage, code, message = "dns", "SOURCE_DNS_FAILED", "The OPC UA hostname could not be resolved. Check DNS from this node."
		case "ETIMEDOUT", "BadTimeout":
			code, message = "SOURCE_TIMEOUT", "The OPC UA operation timed out. Check endpoint reachability and server responsiveness from this node."
		default:
			return sourcehealth.Fail(stage, code, message, err)
		}
		message += " (" + status + ")"
	}
	return sourcehealth.Fail(stage, code, message, err)
}

func (s *Service) checkConnection(ctx context.Context, id int64, def SourceDefinition, c Credential) (string, error) {
	switch {
	case def.Protocol == FileRead:
		u, _ := url.Parse(def.Endpoint)
		if u.Scheme == "http" || u.Scheme == "https" {
			selection := FileSelection{}
			if len(def.File.Resources) > 0 {
				selection = def.File.Resources[0]
			} else {
				selection.Path = def.File.Directories[0].Path
			}
			response, err := fileHTTPGet(ctx, def, selection, c, http.Header{"Range": []string{"bytes=0-0"}})
			if err != nil {
				return "connect", err
			}
			defer response.Body.Close()
			if response.StatusCode == 401 || response.StatusCode == 403 {
				return "authentication", ErrCredential
			}
			if response.StatusCode != 200 && response.StatusCode != 206 {
				return "http", sourcehealth.Fail("http", "SOURCE_HTTP_STATUS", "Source file endpoint returned HTTP "+response.Status, nil)
			}
			_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 1))
			return "response", err
		}
		// 非 HTTP 文件传输只检查网络可达性；完整认证和文件校验属于 data。
		port := u.Port()
		if port == "" {
			port = "445"
			if u.Scheme == "sftp" {
				port = "22"
			}
		}
		conn, err := def.File.dial(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
		if err == nil {
			err = conn.Close()
		}
		return "connect", err
	case def.Protocol == EdgeSQL:
		if def.SQL == nil {
			return "configuration", ErrUnavailable
		}
		if def.SQL.Query == "" {
			return "authentication", s.testSQLConnection(ctx, id, def, c)
		}
		endpoint, err := url.Parse(def.Endpoint)
		if err != nil {
			return "configuration", err
		}
		trust := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: endpoint.Hostname()}
		if def.tlsConfig != nil {
			trust = def.tlsConfig.Clone()
		}
		if def.SQL.CACertificate != "" {
			if trust.RootCAs == nil {
				trust.RootCAs = x509.NewCertPool()
			}
			if !trust.RootCAs.AppendCertsFromPEM([]byte(def.SQL.CACertificate)) {
				return "tls", ErrCredential
			}
		}
		db, err := edgesql.Open(endpoint, c.Username, c.Secret, trust)
		if err != nil {
			return "connect", err
		}
		defer db.Close()
		return "authentication", edgesql.SafeError(ctx, db.PingContext(ctx))
	case (def.Protocol == HTTP || def.Protocol == OAuth) && def.ConnectionRole() != ServerRole:
		// 仅连接和 TLS，不调用可能昂贵的业务 URL 或 OAuth token 端点。
		endpoint, err := url.Parse(def.Endpoint)
		if err != nil {
			return "configuration", err
		}
		port := endpoint.Port()
		if port == "" {
			port = "80"
			if endpoint.Scheme == "https" {
				port = "443"
			}
		}
		conn, err := dialFileSource(ctx, "tcp", net.JoinHostPort(endpoint.Hostname(), port))
		if err != nil {
			return "connect", err
		}
		defer conn.Close()
		if endpoint.Scheme == "https" {
			trust := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: endpoint.Hostname()}
			if def.tlsConfig != nil {
				trust = def.tlsConfig.Clone()
				trust.ServerName = endpoint.Hostname()
			}
			if def.HTTP != nil && def.HTTP.CACertificate != "" {
				if trust.RootCAs == nil {
					trust.RootCAs = x509.NewCertPool()
				}
				trust.RootCAs.AppendCertsFromPEM([]byte(def.HTTP.CACertificate))
			}
			return "tls", tls.Client(conn, trust).HandshakeContext(ctx)
		}
		return "connect", nil
	case def.Protocol == HTTP && def.ConnectionRole() == ServerRole:
		return "listener", s.probeHTTPServer(id, def, c)
	case def.Protocol == OpenProtocol:
		endpoint, err := url.Parse(def.Endpoint)
		if err != nil {
			return "configuration", err
		}
		conn, err := dialFileSource(ctx, "tcp", endpoint.Host)
		if err == nil {
			err = conn.Close()
		}
		return "connect", err
	default:
		if s.runtime == nil {
			return "runtime", ErrUnavailable
		}
		err := s.runtime.Probe(ctx, id, def.Connection(), c)
		if err == nil && def.BACnet != nil && len(def.BACnet.Points) == 0 {
			// Without a point the native BACnet driver only opens a local socket.
			return "udp", nil
		}
		return "protocol", err
	}
}

// 每分钟只调度已到 10 分钟周期的 Source；持久租约防止多实例和重启风暴。
func (s *Service) runSourceHealth(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for i := 0; i < 16 && ctx.Err() == nil; i++ {
				id, release, err := repo.NewSourceStreamRepo(ctx).ClaimSourceHealth(ctx, time.Now(), sourcehealth.Interval)
				if err != nil {
					sourceHealthClaimLog.Errorf(ctx, "Source health scheduler claim failed")
					break
				}
				if id == 0 {
					break
				}
				if _, err := s.CheckSource(ctx, id, sourcehealth.Connection, 10000); err != nil {
					sourceHealthObservationLog.Errorf(ctx, "Source health check observation failed")
				}
				release()
			}
		}
	}
}

// 原生旧入口也使用轻量检查，保留其错误返回约定。
func (s *Service) Probe(ctx context.Context, id int64, input any, timeoutMs int) (map[string]any, error) {
	if input != nil {
		return nil, invalid("document", "saveBeforeTest")
	}
	result, err := s.CheckSource(ctx, id, sourcehealth.Connection, timeoutMs)
	if err != nil {
		return nil, err
	}
	if result.Health != "healthy" {
		cause := error(nil)
		if result.ErrorCode == "SOURCE_TIMEOUT" {
			cause = context.DeadlineExceeded
		}
		return nil, sourcehealth.Fail(result.Stage, result.ErrorCode, result.Message, cause)
	}
	return map[string]any{"health": result.Health, "checkedAt": result.CheckedAt, "mode": result.Mode, "message": result.Message}, nil
}
