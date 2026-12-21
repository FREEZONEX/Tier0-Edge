package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	domainlicense "backend/internal/domain/license"
	"github.com/google/uuid"
)

func microsoftTenantIssuer(tenantID string) string {
	return fmt.Sprintf("https://login.microsoftonline.com/%s/v2.0", url.PathEscape(tenantID))
}

// microsoftTenantIDHint only selects Microsoft's tenant-specific discovery endpoint.
// The returned tenant ID is trusted only after that provider verifies the token signature,
// issuer, audience and the signed tid claim is compared with this value.
func microsoftTenantIDHint(rawIDToken string) (string, error) {
	parts := strings.Split(rawIDToken, ".")
	if len(parts) != 3 {
		return "", errors.New("invalid Microsoft ID token format")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("invalid Microsoft ID token payload")
	}
	var claims struct {
		TenantID string `json:"tid"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", errors.New("invalid Microsoft ID token claims")
	}
	tenantID := strings.TrimSpace(claims.TenantID)
	parsed, err := uuid.Parse(tenantID)
	if err != nil || parsed == uuid.Nil || !strings.EqualFold(tenantID, parsed.String()) {
		return "", errors.New("invalid Microsoft tenant ID")
	}
	return parsed.String(), nil
}

func (s *Service) checkOIDCUserQuota(ctx context.Context) error {
	licenseService := domainlicense.Default()
	if licenseService == nil {
		return nil
	}
	count, err := s.iam.CountEnabledUsers(ctx)
	if err != nil {
		return err
	}
	return licenseService.CheckQuota("max_users", count)
}

func hashOIDCBinding(binding string) string {
	sum := sha256.Sum256([]byte(binding))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func validOIDCBinding(expectedHash, binding string) bool {
	if strings.TrimSpace(binding) == "" {
		return false
	}
	expected, err := base64.RawURLEncoding.DecodeString(expectedHash)
	if err != nil {
		return false
	}
	actual := sha256.Sum256([]byte(binding))
	return len(expected) == len(actual) && subtle.ConstantTimeCompare(expected, actual[:]) == 1
}

func validateOIDCUsername(username string) error {
	username = strings.TrimSpace(username)
	length := utf8.RuneCountInString(username)
	if length < 3 || length > 60 {
		return ErrOIDCUsernameInvalid
	}
	for _, r := range username {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("._-@", r) {
			continue
		}
		return ErrOIDCUsernameInvalid
	}
	return nil
}

func suggestOIDCUsername(preferredUsername, displayName string) string {
	candidate := strings.TrimSpace(preferredUsername)
	if before, _, ok := strings.Cut(candidate, "@"); ok {
		candidate = before
	}
	if candidate == "" {
		candidate = strings.TrimSpace(displayName)
	}
	var builder strings.Builder
	for _, r := range candidate {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || strings.ContainsRune("._-", r) {
			builder.WriteRune(r)
		} else if unicode.IsSpace(r) {
			builder.WriteRune('-')
		}
	}
	result := strings.Trim(builder.String(), ".-_")
	if utf8.RuneCountInString(result) > 60 {
		result = string([]rune(result)[:60])
	}
	if utf8.RuneCountInString(result) < 3 {
		return "user"
	}
	return result
}

func normalizeOIDCRedirect(value string) string {
	value = strings.TrimSpace(value)
	parsed, err := url.Parse(value)
	if value == "" || err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") ||
		strings.HasPrefix(value, "//") || strings.ContainsAny(value, "\\\r\n") || strings.Contains(strings.ToLower(value), "%5c") {
		return ""
	}
	path := parsed.Path
	if path == "/" || path == "/login" || path == "/tier0-login" {
		return ""
	}
	return value
}

func randomURLToken(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

func containsFold(values []string, expected string) bool {
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), expected) {
			return true
		}
	}
	return false
}
