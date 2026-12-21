package unsv2

import (
	"errors"

	"backend/internal/domain/sourcestream"
)

// Preserve the field and reason for API clients and give the operator a readable message.
func sourceConfigurationError(err error) error {
	var field *sourcestream.ValidationError
	if !errors.As(err, &field) {
		if !errors.Is(err, sourcestream.ErrCredential) {
			return err
		}
		field = &sourcestream.ValidationError{Field: "credentials", Code: "invalid"}
	}
	if field.Code == "unsupportedCapability" {
		return err
	}
	message := field.Error()
	switch field.Field + "/" + field.Code {
	case "mqtt/invalid":
		message = "Enter an MQTT client ID and select a QoS of 0, 1 or 2."
	case "mqtt.caCertificate/invalid":
		message = "Use an mqtts:// endpoint and supply a PEM-encoded CA certificate."
	case "http.caCertificate/invalid":
		message = "Provide a PEM-encoded CA certificate for the HTTP connection."
	case "sql.caCertificate/invalid":
		message = "Provide a PEM-encoded CA certificate for the database connection."
	case "modbus.unitId/outOfRange":
		message = "Enter a Modbus unit ID between 1 and 247."
	case "opcua.serverCertificate/invalid":
		message = "Paste one PEM-encoded OPC UA server certificate, including the BEGIN CERTIFICATE and END CERTIFICATE lines."
	case "opcua.securityPolicy/invalid":
		message = "Select a security policy compatible with the OPC UA security mode. None requires policy None. Sign and SignAndEncrypt require an encryption policy."
	case "endpoint/invalid", "endpoint/invalidScheme":
		message = "Enter a complete endpoint URL with the scheme supported by the selected protocol."
	case "endpoint/invalidPort":
		message = "Enter an endpoint port from 1 to 65535."
	case "credentials/invalid":
		message = "Check that the credential type and required values match the authentication method for this Source."
	case "credentials.values.caCertificatePem/invalid":
		message = "Supply a valid PEM trust certificate. OPC UA accepts a server certificate. Other protocols require a CA certificate."
	case "credentials.values.caCertificatePem/outsideValidity":
		message = "The trust certificate is expired or not yet valid. Check its validity dates and the node clock."
	case "credentials.values.clientCertificatePem/invalidPair", "credentials.values.clientCertificatePem/pairRequired":
		message = "Provide the client certificate and its matching private key, both in PEM format."
	case "credentials.values.clientCertificatePem/outsideValidity":
		message = "The client certificate is expired or not yet valid. Check its validity dates and the node clock."
	}
	return &Fault{Code: "INVALID_REQUEST", Path: field.Field, Reason: field.Code, Message: message, Repair: "Correct the indicated Source field and retry."}
}
