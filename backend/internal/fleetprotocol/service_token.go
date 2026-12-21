package fleetprotocol

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var ErrServiceTokenUnauthorized = errors.New("Fleet service token unauthorized")

// ServiceClaims is shared by Backend business execution and Agent management.
// Signature verification alone never grants an operation: receivers must also
// pin the issuer, audience, subject, exact scope and resource.
type ServiceClaims struct {
	SessionID      string `json:"sessionId,omitempty"`
	RequestHash    string `json:"requestHash,omitempty"`
	InstallationID string `json:"installationId,omitempty"`
	RegisteredAt   int64  `json:"registeredAt,omitempty"`
	Automatic      bool   `json:"automatic,omitempty"`
	Issuer         string `json:"iss"`
	Audience       string `json:"aud"`
	Subject        string `json:"sub"`
	Scope          string `json:"scope"`
	ResourceID     string `json:"resourceId"`
	GrantID        string `json:"grantId,omitempty"`
	GrantRevision  int64  `json:"grantRevision,omitempty"`
	IssuedAt       int64  `json:"iat"`
	ExpiresAt      int64  `json:"exp"`
	TokenID        string `json:"jti"`
}

func VerifyServiceToken(token, public string) (ServiceClaims, error) {
	var claims ServiceClaims
	if len(token) > 8192 {
		return claims, ErrServiceTokenUnauthorized
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims, ErrServiceTokenUnauthorized
	}
	key, err := base64.RawURLEncoding.DecodeString(public)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return claims, ErrServiceTokenUnauthorized
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return claims, ErrServiceTokenUnauthorized
	}
	var header struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
		Kid string `json:"kid"`
	}
	sum := sha256.Sum256(key)
	if json.Unmarshal(raw, &header) != nil || header.Alg != "EdDSA" || header.Typ != "JWT" || header.Kid != hex.EncodeToString(sum[:]) {
		return claims, ErrServiceTokenUnauthorized
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(key, []byte(parts[0]+"."+parts[1]), sig) {
		return claims, ErrServiceTokenUnauthorized
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(body, &claims) != nil {
		return claims, ErrServiceTokenUnauthorized
	}
	now := time.Now().Unix()
	if claims.IssuedAt > now+30 || claims.IssuedAt < now-120 || claims.ExpiresAt <= now || claims.ExpiresAt > claims.IssuedAt+120 || claims.TokenID == "" {
		return claims, ErrServiceTokenUnauthorized
	}
	return claims, nil
}
