package contextx

import (
	"context"
	"strings"
)

// FleetTaskSubject is populated only by the Fleet authentication middleware.
// It grants no local user identity, role, or administrator permissions.
type FleetTaskSubject struct {
	// Present only for node-verified signed engineer-role runtime calls.
	EngineerAction   string
	EngineerSiteWide bool
	Automatic        bool
	NodeID           string
	Scope            string
	ResourceID       string
	GrantID          string
	GrantRevision    int64
}

type Subject struct {
	FleetTask        *FleetTaskSubject
	UserID           int64
	UserName         string
	Email            string
	AuthType         string
	PasswordVersion  int64 `json:"-"`
	APIKeyID         int64
	APIKeyName       string
	APIKeyPrefix     string
	APIKeyAppID      string
	APIKeyUsageType  string
	KeyType          string
	APIKeyPermission string
	MCPRestricted    bool     `json:"mcpRestricted,omitempty"`
	MCPScopes        []string `json:"mcpScopes,omitempty"`
	MCPGrantID       string   `json:"mcpGrantId,omitempty"`
	ResourceKeys     map[string]struct{}
	UIActions        []string
}

type subjectKey struct{}

func WithSubject(ctx context.Context, subject Subject) context.Context {
	return context.WithValue(ctx, subjectKey{}, subject)
}

func SubjectFrom(ctx context.Context) (Subject, bool) {
	subject, ok := ctx.Value(subjectKey{}).(Subject)
	return subject, ok
}

// HasIdentity 校验已认证主体的身份形状；工作负载不能借创建人充当人员。
// Fleet 任务保留独立的授权路径，不作为普通 API 身份使用。
func HasIdentity(subject Subject) bool {
	if subject.FleetTask != nil || subject.UserID < 0 {
		return false
	}
	if subject.UserID > 0 {
		return true
	}
	if subject.AuthType != "apiKey" || subject.APIKeyID <= 0 {
		return false
	}
	return subject.KeyType == "service" && subject.APIKeyAppID == "" && subject.APIKeyUsageType != "app-data" ||
		subject.KeyType == "app" && subject.APIKeyUsageType == "app-data" && subject.APIKeyAppID != "" && strings.TrimSpace(subject.APIKeyAppID) == subject.APIKeyAppID
}

func HasResource(subject Subject, resourceKey string) bool {
	if resourceKey == "" {
		return true
	}
	_, ok := subject.ResourceKeys[resourceKey]
	return ok
}
