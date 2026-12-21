package repo

import (
	"encoding/base64"
	"strconv"
	"strings"
	"time"
)

// New RAW identities bind the original ingress deadline to the identity. A
// replay cannot renew it by changing the timestamp or the broker configuration.
// Both UUID entropy and the complete deterministic interval digest fit in 64 bytes.
func StreamRawMessageID(identity []byte, expires time.Time) string {
	return "raw1." + strconv.FormatInt(expires.UnixMilli(), 36) + "." + base64.RawURLEncoding.EncodeToString(identity)
}

func StreamDurableRawMessageID(identity []byte) string {
	return "raw2." + base64.RawURLEncoding.EncodeToString(identity)
}

func IsDurableRawMessageID(id string) bool {
	encoded, ok := strings.CutPrefix(id, "raw2.")
	if !ok || len(encoded) != 22 && len(encoded) != 43 {
		return false
	}
	identity, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	return err == nil && (len(identity) == 16 || len(identity) == 32) && base64.RawURLEncoding.EncodeToString(identity) == encoded
}

// StreamRawExpiry returns zero for historical identities and other origins.
func StreamRawExpiry(id string) int64 {
	tail, ok := strings.CutPrefix(id, "raw1.")
	if !ok {
		return 0
	}
	stamp, digest, ok := strings.Cut(tail, ".")
	if !ok || len(digest) != 22 && len(digest) != 43 {
		return 0
	}
	ms, err := strconv.ParseInt(stamp, 36, 64)
	if err != nil || ms <= 0 || strconv.FormatInt(ms, 36) != stamp {
		return 0
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(digest)
	if err != nil || (len(raw) != 16 && len(raw) != 32) || base64.RawURLEncoding.EncodeToString(raw) != digest {
		return 0
	}
	return ms
}
