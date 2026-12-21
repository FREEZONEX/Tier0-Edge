package lineage

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// ErrTokenUnreadable means the stored token can no longer be decrypted, for
// example after the deployment secret changed; the administrator enters it again.
var ErrTokenUnreadable = errors.New("the stored OpenLineage token cannot be read; enter it again")

const maxTokenLen = 8192

// The token is encrypted with a key derived for this purpose from the
// deployment secret, the same way identity provider secrets are kept.
func (s *Service) tokenCipher() (cipher.AEAD, error) {
	if len(s.tokenSecret) == 0 {
		return nil, errors.New("OpenLineage token encryption is not configured")
	}
	sum := sha256.Sum256(append([]byte("tier0:openlineage-token:v1:"), s.tokenSecret...))
	block, err := aes.NewCipher(sum[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (s *Service) sealToken(token string) (string, error) {
	aead, err := s.tokenCipher()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(token), []byte(settingsKey))), nil
}

func (s *Service) openToken(sealed string) (string, error) {
	if sealed == "" {
		return "", ErrTokenUnreadable
	}
	aead, err := s.tokenCipher()
	if err != nil {
		return "", err
	}
	raw, err := base64.RawStdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < aead.NonceSize() {
		return "", ErrTokenUnreadable
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(settingsKey))
	if err != nil {
		return "", ErrTokenUnreadable
	}
	return string(plain), nil
}

// normalizeToken accepts a pasted "Bearer <token>" and rejects values that
// cannot be sent in one header.
func normalizeToken(token string) (string, error) {
	token = strings.TrimSpace(token)
	if len(token) > 7 && strings.EqualFold(token[:7], "bearer ") {
		token = strings.TrimSpace(token[7:])
	}
	if len(token) > maxTokenLen || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return "", &FieldError{Field: "token", Reason: "invalid"}
	}
	return token, nil
}
