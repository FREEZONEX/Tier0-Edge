package lineage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"backend/internal/domain/sourcestream"
	"backend/internal/openlineage"
	"backend/internal/repo"
)

// Settings and delivery state live in sys_setting; the feature adds no table.
const (
	settingsKey = "datacatalog.openlineage"
	stateKey    = "datacatalog.openlineage.state"
)

const (
	DefaultIntervalSeconds = 300
	MinIntervalSeconds     = 60
	MaxIntervalSeconds     = 86400
	maxNamespaceLen        = 255
	maxPathLen             = 512
	maxEndpointLen         = 2048
)

// AuthType says how requests to the catalog are authenticated.
type AuthType string

const (
	AuthNone   AuthType = "none"
	AuthBearer AuthType = "bearer"
)

// DefaultPaths are the lineage endpoints each target type documents, relative
// to the catalog address.
var DefaultPaths = map[openlineage.Profile]string{
	openlineage.ProfileAtlan:     "/events/openlineage/generic-openlineage/api/v1/lineage",
	openlineage.ProfileSnowflake: "/api/v2/lineage/external-lineage",
	openlineage.ProfileGeneric:   "/api/v1/lineage",
}

var (
	ErrInvalidSettings = errors.New("invalid OpenLineage settings")
	ErrRevision        = errors.New("OpenLineage settings were changed by someone else")
	ErrBusy            = errors.New("an OpenLineage synchronization is already running")
)

// FieldError names the setting that failed validation.
type FieldError struct {
	Field  string
	Reason string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Reason }
func (e *FieldError) Unwrap() error { return ErrInvalidSettings }

// Settings selects where lineage is sent and how it is named. The token is
// write-only: it is stored encrypted next to these fields and never returned.
type Settings struct {
	Enabled bool `json:"enabled"`
	// Endpoint is the catalog base address; Path is appended to it.
	Endpoint         string              `json:"endpoint,omitempty"`
	AuthType         AuthType            `json:"authType,omitempty"`
	HasToken         bool                `json:"hasToken"`
	Path             string              `json:"path,omitempty"`
	Profile          openlineage.Profile `json:"profile,omitempty"`
	JobNamespace     string              `json:"jobNamespace,omitempty"`
	DatasetNamespace string              `json:"datasetNamespace,omitempty"`
	IntervalSeconds  int64               `json:"intervalSeconds,omitempty"`
	IncludeApps      bool                `json:"includeApps"`
	Revision         int64               `json:"revision"`
	UpdatedAt        int64               `json:"updatedAt,omitempty"`
	UpdatedBy        int64               `json:"updatedBy,omitempty"`
}

// storedSettings is the sys_setting value: the settings plus the sealed token.
type storedSettings struct {
	Settings
	TokenSealed string `json:"tokenSealed,omitempty"`
}

func defaultSettings() Settings {
	return Settings{AuthType: AuthBearer, Profile: openlineage.ProfileAtlan, Path: DefaultPaths[openlineage.ProfileAtlan],
		IntervalSeconds: DefaultIntervalSeconds, IncludeApps: true}
}

func (s Settings) interval() time.Duration {
	if s.IntervalSeconds < MinIntervalSeconds || s.IntervalSeconds > MaxIntervalSeconds {
		return DefaultIntervalSeconds * time.Second
	}
	return time.Duration(s.IntervalSeconds) * time.Second
}

// Scope identifies one target and naming choice. Everything sent under one
// scope is resent when the scope changes.
func (s Settings) Scope() string {
	raw, _ := json.Marshal([]any{s.Endpoint, s.Path, s.Profile, s.JobNamespace, s.DatasetNamespace, s.IncludeApps})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:12])
}

// normalize applies defaults and validates the settings an administrator saves.
func (s Settings) normalize() (Settings, error) {
	s.Endpoint = strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	s.Path = strings.TrimSpace(s.Path)
	s.JobNamespace = strings.TrimSpace(s.JobNamespace)
	s.DatasetNamespace = strings.TrimRight(strings.TrimSpace(s.DatasetNamespace), "/")
	if s.Profile == "" {
		s.Profile = openlineage.ProfileAtlan
	}
	if !s.Profile.Valid() {
		return s, &FieldError{Field: "profile", Reason: "unsupported"}
	}
	if s.AuthType == "" {
		s.AuthType = AuthBearer
	}
	if s.AuthType != AuthNone && s.AuthType != AuthBearer {
		return s, &FieldError{Field: "authType", Reason: "unsupported"}
	}
	if s.Endpoint != "" {
		if reason := endpointProblem(s.Endpoint); reason != "" {
			return s, &FieldError{Field: "endpoint", Reason: reason}
		}
	}
	if s.Path == "" {
		s.Path = DefaultPaths[s.Profile]
	}
	if s.IntervalSeconds == 0 {
		s.IntervalSeconds = DefaultIntervalSeconds
	}
	if s.IntervalSeconds < MinIntervalSeconds || s.IntervalSeconds > MaxIntervalSeconds {
		return s, &FieldError{Field: "intervalSeconds", Reason: "outOfRange"}
	}
	if !strings.HasPrefix(s.Path, "/") || len(s.Path) > maxPathLen || strings.ContainsAny(s.Path, "?# \t\r\n") || strings.Contains(s.Path, "..") {
		return s, &FieldError{Field: "path", Reason: "invalid"}
	}
	if utf8.RuneCountInString(s.JobNamespace) > maxNamespaceLen || strings.ContainsAny(s.JobNamespace, "\r\n\t") {
		return s, &FieldError{Field: "jobNamespace", Reason: "invalid"}
	}
	if s.DatasetNamespace != "" {
		parsed, err := url.Parse(s.DatasetNamespace)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
			utf8.RuneCountInString(s.DatasetNamespace) > maxNamespaceLen {
			return s, &FieldError{Field: "datasetNamespace", Reason: "invalid"}
		}
	}
	if s.Enabled {
		if s.Endpoint == "" {
			return s, &FieldError{Field: "endpoint", Reason: "required"}
		}
		if s.JobNamespace == "" {
			return s, &FieldError{Field: "jobNamespace", Reason: "required"}
		}
	}
	return s, nil
}

// endpointProblem checks the form of a catalog address. Addresses that only
// resolve to forbidden hosts are refused again on every connection.
func endpointProblem(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > maxEndpointLen || strings.ContainsFunc(endpoint, func(r rune) bool { return r <= ' ' || r == 0x7f }) ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" {
		return "invalid"
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return "notAllowed"
	}
	if ip, err := netip.ParseAddr(host); err == nil && !sourcestream.OutboundHTTPAddressAllowed(host, ip) {
		return "notAllowed"
	}
	return ""
}

// endpointOrigin is the scheme, host and port a token is bound to.
func endpointOrigin(endpoint string) string {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" {
		return ""
	}
	return strings.ToLower(parsed.Scheme + "://" + parsed.Host)
}

func loadSettings(ctx context.Context, db any) (Settings, error) {
	stored, err := loadStored(ctx, db)
	return stored.Settings, err
}

func loadStored(ctx context.Context, db any) (storedSettings, error) {
	stored := storedSettings{Settings: defaultSettings()}
	raw, err := repo.NewSystemSettingRepo(db).GetSetting(ctx, settingsKey)
	if errors.Is(err, repo.ErrNotFound) {
		return stored, nil
	}
	if err != nil {
		return storedSettings{}, err
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return storedSettings{}, err
	}
	stored.HasToken = stored.TokenSealed != ""
	// Settings saved before the catalog address was configurable have none
	// and cannot be delivered until an administrator enters one.
	if stored.Endpoint == "" {
		stored.Enabled = false
	}
	return stored, nil
}

func saveStored(ctx context.Context, db any, stored storedSettings) error {
	stored.HasToken = stored.TokenSealed != ""
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	return repo.NewSystemSettingRepo(db).PutSetting(ctx, settingsKey, string(raw))
}
