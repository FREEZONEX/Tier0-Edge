package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"backend/internal/repo"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"
)

const (
	oidcStateTTL        = 10 * time.Minute
	oidcPendingTTL      = 15 * time.Minute
	oidcLockTTL         = 30 * time.Second
	oidcLinkMaxAttempts = int64(5)
	oidcSubjectMaxBytes = 255
	// Existing IAM nicknames use sys_user_info.nick_name VARCHAR(60), independently of business object names.
	oidcNicknameMaxRunes     = 60
	oidcRegistrationQuotaKey = "auth:oidc:registration-quota"
)

var (
	ErrOIDCDisabled             = errors.New("auth.oidcDisabled")
	ErrOIDCUnavailable          = errors.New("auth.oidcUnavailable")
	ErrOIDCStateInvalid         = errors.New("auth.oidcStateInvalid")
	ErrOIDCIdentityInvalid      = errors.New("auth.oidcIdentityInvalid")
	ErrOIDCPendingInvalid       = errors.New("auth.oidcPendingInvalid")
	ErrOIDCIdentityConflict     = errors.New("auth.oidcIdentityConflict")
	ErrOIDCUsernameInvalid      = errors.New("auth.oidcUsernameInvalid")
	ErrOIDCUsernameTaken        = errors.New("auth.oidcUsernameTaken")
	ErrOIDCLinkUnauthorized     = errors.New("auth.oidcLinkUnauthorized")
	ErrOIDCLinkAttempts         = errors.New("auth.oidcLinkAttemptsExceeded")
	ErrOIDCRegistrationDisabled = errors.New("auth.oidcRegistrationDisabled")
	ErrOIDCRegistrationBusy     = errors.New("auth.oidcRegistrationBusy")
)

type OIDCAuthorizationResult struct {
	AuthorizationURL string
	BrowserBinding   string
}

type OIDCCallbackResult struct {
	Login          *LoginResult
	PendingTicket  string
	PendingBinding string
	RedirectURI    string
}

type OIDCPendingView struct {
	DisplayName       string
	Email             string
	SuggestedUsername string
	AllowRegistration bool
	MFAAuthenticated  bool
	RedirectURI       string
}

type oidcLoginState struct {
	ProviderID   string `json:"providerId"`
	Revision     int64  `json:"revision"`
	Nonce        string `json:"nonce"`
	CodeVerifier string `json:"codeVerifier"`
	RedirectURI  string `json:"redirectUri"`
	BindingHash  string `json:"bindingHash"`
}

type oidcPendingIdentity struct {
	ProviderID        string `json:"providerId"`
	Revision          int64  `json:"revision"`
	Issuer            string `json:"issuer"`
	Subject           string `json:"subject"`
	DisplayName       string `json:"displayName"`
	Email             string `json:"email"`
	SuggestedUsername string `json:"suggestedUsername"`
	MFAAuthenticated  bool   `json:"mfaAuthenticated,omitempty"`
	RedirectURI       string `json:"redirectUri"`
	BindingHash       string `json:"bindingHash"`
}

// CallbackURL comes from the configured public base, never an untrusted Host header.
func (s *OIDCService) CallbackURL(providerID string) string {
	return strings.TrimRight(s.callbackBase, "/") + "/api/core/auth/sso/" + url.PathEscape(providerID) + "/callback"
}

func (s *OIDCService) CookieSecure() bool {
	if s == nil {
		return false
	}
	u, err := url.Parse(s.callbackBase)
	return err == nil && u.Scheme == "https"
}

func (s *OIDCService) LoginEnabled(ctx context.Context, providerID string) bool {
	_, _, err := s.provider(ctx, providerID)
	return err == nil
}

func (s *OIDCService) AuthorizationURL(ctx context.Context, providerID, redirectURI string) (OIDCAuthorizationResult, error) {
	row, secret, err := s.provider(ctx, providerID)
	if err != nil {
		return OIDCAuthorizationResult{}, err
	}
	_, config, err := s.protocolConfig(ctx, row, secret)
	if err != nil {
		return OIDCAuthorizationResult{}, fmt.Errorf("%w: %v", ErrOIDCUnavailable, err)
	}
	state, err := randomURLToken(32)
	if err != nil {
		return OIDCAuthorizationResult{}, err
	}
	nonce, err := randomURLToken(32)
	if err != nil {
		return OIDCAuthorizationResult{}, err
	}
	verifier, err := randomURLToken(48)
	if err != nil {
		return OIDCAuthorizationResult{}, err
	}
	binding, err := randomURLToken(32)
	if err != nil {
		return OIDCAuthorizationResult{}, err
	}
	value := oidcLoginState{ProviderID: row.ID, Revision: row.Revision, Nonce: nonce, CodeVerifier: verifier, RedirectURI: normalizeOIDCRedirect(redirectURI), BindingHash: hashOIDCBinding(binding)}
	payload, err := json.Marshal(value)
	if err != nil {
		return OIDCAuthorizationResult{}, err
	}
	if err := s.cache.SetString(ctx, oidcCacheKey(row.ID, "state", state), string(payload), oidcStateTTL); err != nil {
		return OIDCAuthorizationResult{}, fmt.Errorf("%w: %v", ErrOIDCUnavailable, err)
	}
	challenge := sha256.Sum256([]byte(verifier))
	return OIDCAuthorizationResult{
		AuthorizationURL: config.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.SetAuthURLParam("code_challenge", base64.RawURLEncoding.EncodeToString(challenge[:])), oauth2.SetAuthURLParam("code_challenge_method", "S256")),
		BrowserBinding:   binding,
	}, nil
}

func (s *OIDCService) Callback(ctx context.Context, providerID, state, code, providerError, binding string) (OIDCCallbackResult, error) {
	row, secret, err := s.provider(ctx, providerID)
	if err != nil {
		return OIDCCallbackResult{}, err
	}
	if strings.TrimSpace(state) == "" {
		return OIDCCallbackResult{}, ErrOIDCStateInvalid
	}
	payload, err := s.cache.TakeString(ctx, oidcCacheKey(row.ID, "state", state))
	if err != nil {
		return OIDCCallbackResult{}, ErrOIDCStateInvalid
	}
	var loginState oidcLoginState
	if json.Unmarshal([]byte(payload), &loginState) != nil || loginState.ProviderID != row.ID || loginState.Revision != row.Revision || loginState.Nonce == "" || loginState.CodeVerifier == "" || !validOIDCBinding(loginState.BindingHash, binding) {
		return OIDCCallbackResult{}, ErrOIDCStateInvalid
	}
	if providerError != "" || strings.TrimSpace(code) == "" {
		return OIDCCallbackResult{}, ErrOIDCIdentityInvalid
	}
	provider, config, err := s.protocolConfig(ctx, row, secret)
	if err != nil {
		return OIDCCallbackResult{}, fmt.Errorf("%w: %v", ErrOIDCUnavailable, err)
	}
	requestCtx := oidc.ClientContext(ctx, newOIDCHTTPClient())
	token, err := config.Exchange(requestCtx, code, oauth2.SetAuthURLParam("code_verifier", loginState.CodeVerifier))
	if err != nil {
		return OIDCCallbackResult{}, ErrOIDCIdentityInvalid
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return OIDCCallbackResult{}, ErrOIDCIdentityInvalid
	}
	idToken, err := verifyOIDCIDToken(requestCtx, row, provider, rawIDToken)
	if err != nil {
		return OIDCCallbackResult{}, ErrOIDCIdentityInvalid
	}
	var claims struct {
		Nonce             string `json:"nonce"`
		AuthorizedParty   string `json:"azp"`
		Name              string `json:"name"`
		Email             string `json:"email"`
		PreferredUsername string `json:"preferred_username"`
		UPN               string `json:"upn"`
	}
	if idToken.Claims(&claims) != nil || claims.Nonce != loginState.Nonce || idToken.IssuedAt.IsZero() || idToken.Subject == "" || strings.TrimSpace(idToken.Subject) != idToken.Subject || len(idToken.Subject) > oidcSubjectMaxBytes || (len(idToken.Audience) > 1 && claims.AuthorizedParty != row.ClientID) || (claims.AuthorizedParty != "" && claims.AuthorizedParty != row.ClientID) {
		return OIDCCallbackResult{}, ErrOIDCIdentityInvalid
	}
	// Source edits while discovery/token exchange was in flight must not complete a stale login.
	if err := s.requireRevision(ctx, row.ID, row.Revision); err != nil {
		return OIDCCallbackResult{}, err
	}
	username := strings.TrimSpace(claims.PreferredUsername)
	if username == "" {
		// AD FS 可能返回 upn；它仅用于建议用户名，不作为身份标识或邮箱。
		username = strings.TrimSpace(claims.UPN)
	}
	// AMR only informs the first-login view; the identity provider owns MFA policy.
	var methods struct {
		AMR []string `json:"amr"`
	}
	mfa := idToken.Claims(&methods) == nil && containsFold(methods.AMR, "mfa")
	pending := oidcPendingIdentity{
		ProviderID: row.ID, Revision: row.Revision, Issuer: idToken.Issuer, Subject: idToken.Subject,
		DisplayName: strings.TrimSpace(claims.Name), Email: strings.TrimSpace(claims.Email),
		SuggestedUsername: suggestOIDCUsername(username, claims.Name), MFAAuthenticated: mfa,
		RedirectURI: loginState.RedirectURI,
	}
	if login, found, err := s.loginIdentity(ctx, pending); err != nil {
		return OIDCCallbackResult{}, err
	} else if found {
		return OIDCCallbackResult{Login: &login, RedirectURI: pending.RedirectURI}, nil
	}
	ticket, err := randomURLToken(32)
	if err != nil {
		return OIDCCallbackResult{}, err
	}
	pendingBinding, err := randomURLToken(32)
	if err != nil {
		return OIDCCallbackResult{}, err
	}
	pending.BindingHash = hashOIDCBinding(pendingBinding)
	payloadBytes, err := json.Marshal(pending)
	if err != nil {
		return OIDCCallbackResult{}, err
	}
	if err := s.cache.SetString(ctx, oidcCacheKey(row.ID, "pending", ticket), string(payloadBytes), oidcPendingTTL); err != nil {
		return OIDCCallbackResult{}, fmt.Errorf("%w: %v", ErrOIDCUnavailable, err)
	}
	if row.AllowRegistration && username != "" && validateOIDCUsername(pending.SuggestedUsername) == nil {
		login, err := s.CompleteRegistration(ctx, providerID, ticket, pendingBinding, pending.SuggestedUsername)
		if err == nil {
			return OIDCCallbackResult{Login: &login, RedirectURI: pending.RedirectURI}, nil
		}
		if !errors.Is(err, ErrOIDCUsernameTaken) {
			return OIDCCallbackResult{}, err
		}
	}
	return OIDCCallbackResult{PendingTicket: ticket, PendingBinding: pendingBinding, RedirectURI: pending.RedirectURI}, nil
}

func (s *OIDCService) Pending(ctx context.Context, providerID, ticket, binding string) (OIDCPendingView, error) {
	pending, row, err := s.pending(ctx, providerID, ticket, binding)
	if err != nil {
		return OIDCPendingView{}, err
	}
	return OIDCPendingView{DisplayName: pending.DisplayName, Email: pending.Email, SuggestedUsername: pending.SuggestedUsername, AllowRegistration: row.AllowRegistration, MFAAuthenticated: pending.MFAAuthenticated, RedirectURI: pending.RedirectURI}, nil
}

func (s *OIDCService) UsernameAvailable(ctx context.Context, providerID, ticket, binding, username string) (bool, error) {
	_, row, err := s.pending(ctx, providerID, ticket, binding)
	if err != nil {
		return false, err
	}
	if !row.AllowRegistration {
		return false, ErrOIDCRegistrationDisabled
	}
	if validateOIDCUsername(username) != nil {
		return false, ErrOIDCUsernameInvalid
	}
	return s.auth.iam.UsernameAvailable(ctx, strings.TrimSpace(username))
}

func (s *OIDCService) CompleteRegistration(ctx context.Context, providerID, ticket, binding, username string) (LoginResult, error) {
	pending, row, release, err := s.lockPending(ctx, providerID, ticket, binding)
	if err != nil {
		return LoginResult{}, err
	}
	succeeded := false
	defer func() { release(succeeded) }()
	if !row.AllowRegistration {
		return LoginResult{}, ErrOIDCRegistrationDisabled
	}
	if login, found, err := s.loginIdentity(ctx, pending); err != nil {
		return LoginResult{}, err
	} else if found {
		succeeded = true
		return login, nil
	}
	username = strings.TrimSpace(username)
	if validateOIDCUsername(username) != nil {
		return LoginResult{}, ErrOIDCUsernameInvalid
	}
	sum := sha256.Sum256([]byte(strings.ToLower(username)))
	unlock, err := s.acquireLock(ctx, "auth:oidc:username:"+base64.RawURLEncoding.EncodeToString(sum[:]))
	if err != nil {
		return LoginResult{}, err
	}
	defer unlock(false)
	available, err := s.auth.iam.UsernameAvailable(ctx, username)
	if err != nil {
		return LoginResult{}, err
	}
	if !available {
		return LoginResult{}, ErrOIDCUsernameTaken
	}
	password, err := randomURLToken(48)
	if err != nil {
		return LoginResult{}, err
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return LoginResult{}, err
	}
	// Different usernames/sources share the same platform user quota. Serialize this
	// new registration path around count + create, without changing existing login paths.
	quotaUnlock, err := s.acquireLock(ctx, oidcRegistrationQuotaKey)
	if err != nil {
		return LoginResult{}, err
	}
	defer quotaUnlock(false)
	if err := s.auth.checkOIDCUserQuota(ctx); err != nil {
		return LoginResult{}, err
	}
	if err := s.requireRevision(ctx, row.ID, row.Revision); err != nil {
		return LoginResult{}, err
	}
	user, err := s.auth.iam.CreateOIDCUser(ctx, repo.UserCreate{UserName: username, NickName: oidcNickname(pending.DisplayName), Email: pending.Email, Password: string(passwordHash), Status: 1, IsRandomPwd: false, RoleID: repo.SystemRoleOperatorID}, pending.identity(), row.DefaultUserGroupID)
	if errors.Is(err, repo.ErrUserAccountDuplicate) {
		return LoginResult{}, ErrOIDCUsernameTaken
	}
	if errors.Is(err, repo.ErrDuplicate) {
		return LoginResult{}, ErrOIDCIdentityConflict
	}
	if err != nil {
		return LoginResult{}, err
	}
	login, err := s.auth.loginUser(ctx, user, false)
	if err != nil {
		return LoginResult{}, err
	}
	succeeded = true
	return login, nil
}

func (s *OIDCService) LinkIdentity(ctx context.Context, providerID, ticket, binding, username, password string) (LoginResult, error) {
	pending, row, release, err := s.lockPending(ctx, providerID, ticket, binding)
	if err != nil {
		return LoginResult{}, err
	}
	succeeded := false
	defer func() { release(succeeded) }()
	if login, found, err := s.loginIdentity(ctx, pending); err != nil {
		return LoginResult{}, err
	} else if found {
		succeeded = true
		return login, nil
	}
	// Reserve an attempt atomically before checking the password. Cache failures fail closed.
	attempts, err := s.cache.Increment(ctx, oidcCacheKey(row.ID, "attempts", ticket), oidcPendingTTL)
	if err != nil {
		return LoginResult{}, ErrOIDCUnavailable
	}
	if attempts > oidcLinkMaxAttempts {
		return LoginResult{}, ErrOIDCLinkAttempts
	}
	user, err := s.auth.iam.GetUserByUsername(ctx, strings.TrimSpace(username))
	if err != nil || user.Status != 1 || bcrypt.CompareHashAndPassword([]byte(user.Password), []byte(password)) != nil {
		return LoginResult{}, ErrOIDCLinkUnauthorized
	}
	if err := s.requireRevision(ctx, row.ID, row.Revision); err != nil {
		return LoginResult{}, err
	}
	if err := s.auth.iam.LinkOIDCIdentity(ctx, user.ID, pending.identity()); err != nil {
		if errors.Is(err, repo.ErrDuplicate) {
			return LoginResult{}, ErrOIDCIdentityConflict
		}
		return LoginResult{}, err
	}
	login, err := s.auth.loginUser(ctx, user, UsesDefaultPassword(user))
	if err != nil {
		return LoginResult{}, err
	}
	succeeded = true
	return login, nil
}

func (s *OIDCService) loginIdentity(ctx context.Context, pending oidcPendingIdentity) (LoginResult, bool, error) {
	identity, err := s.auth.iam.FindOIDCIdentity(ctx, pending.ProviderID, pending.Issuer, pending.Subject)
	if errors.Is(err, repo.ErrNotFound) {
		return LoginResult{}, false, nil
	}
	if err != nil {
		return LoginResult{}, false, err
	}
	user, err := s.auth.iam.GetUserByID(ctx, identity.UserID)
	if err != nil {
		return LoginResult{}, false, ErrOIDCIdentityConflict
	}
	login, err := s.auth.loginUser(ctx, user, UsesDefaultPassword(user))
	return login, true, err
}

func (s *OIDCService) pending(ctx context.Context, providerID, ticket, binding string) (oidcPendingIdentity, repo.IdentityProvider, error) {
	row, _, err := s.provider(ctx, providerID)
	if err != nil {
		return oidcPendingIdentity{}, row, err
	}
	if ticket == "" {
		return oidcPendingIdentity{}, row, ErrOIDCPendingInvalid
	}
	payload, err := s.cache.GetString(ctx, oidcCacheKey(row.ID, "pending", ticket))
	if err != nil {
		return oidcPendingIdentity{}, row, ErrOIDCPendingInvalid
	}
	var value oidcPendingIdentity
	if json.Unmarshal([]byte(payload), &value) != nil || value.ProviderID != row.ID || value.Revision != row.Revision || !oidcPendingIssuerMatches(row.Issuer, value.Issuer) || value.Subject == "" || !validOIDCBinding(value.BindingHash, binding) {
		return oidcPendingIdentity{}, row, ErrOIDCPendingInvalid
	}
	return value, row, nil
}

func (s *OIDCService) lockPending(ctx context.Context, providerID, ticket, binding string) (oidcPendingIdentity, repo.IdentityProvider, func(bool), error) {
	_, row, err := s.pending(ctx, providerID, ticket, binding)
	if err != nil {
		return oidcPendingIdentity{}, row, nil, err
	}
	release, err := s.acquireLock(ctx, oidcCacheKey(row.ID, "processing", ticket), oidcCacheKey(row.ID, "pending", ticket), oidcCacheKey(row.ID, "attempts", ticket))
	if err != nil {
		return oidcPendingIdentity{}, row, nil, err
	}
	// Re-read after acquiring the lock: another request may have consumed this ticket.
	pending, row, err := s.pending(ctx, providerID, ticket, binding)
	if err != nil {
		release(false)
		return pending, row, nil, err
	}
	return pending, row, release, nil
}

func (s *OIDCService) acquireLock(ctx context.Context, key string, consumeKeys ...string) (func(bool), error) {
	owner, err := randomURLToken(24)
	if err != nil {
		return nil, err
	}
	locked, err := s.cache.SetNX(ctx, key, owner, oidcLockTTL)
	if err != nil {
		return nil, ErrOIDCUnavailable
	}
	if !locked {
		return nil, ErrOIDCRegistrationBusy
	}
	return func(consume bool) {
		var related []string
		if consume {
			related = consumeKeys
		}
		releaseCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = s.cache.DeleteIfValue(releaseCtx, key, owner, related...)
	}, nil
}

func (s *OIDCService) requireRevision(ctx context.Context, providerID string, revision int64) error {
	row, _, err := s.provider(ctx, providerID)
	if err != nil {
		return err
	}
	if row.Revision != revision {
		return ErrOIDCStateInvalid
	}
	return nil
}

func (p oidcPendingIdentity) identity() repo.OIDCIdentity {
	return repo.OIDCIdentity{ProviderID: p.ProviderID, Issuer: p.Issuer, SubjectID: p.Subject}
}

func oidcCacheKey(providerID, purpose, value string) string {
	return "auth:oidc:" + providerID + ":" + purpose + ":" + value
}

func oidcNickname(displayName string) string {
	runes := []rune(strings.TrimSpace(displayName))
	if len(runes) > oidcNicknameMaxRunes {
		runes = runes[:oidcNicknameMaxRunes]
	}
	return string(runes)
}

func (s *OIDCService) protocolConfig(ctx context.Context, row repo.IdentityProvider, secret string) (*oidc.Provider, *oauth2.Config, error) {
	if !validOIDCURL(row.Issuer) || !validOIDCURL(s.CallbackURL(row.ID)) {
		return nil, nil, ErrOIDCIdentityInvalid
	}
	requestCtx := oidc.ClientContext(ctx, newOIDCHTTPClient())
	provider, err := discoverOIDCProvider(requestCtx, row.Issuer)
	if err != nil {
		return nil, nil, err
	}
	if err := validateOIDCMetadata(provider, row.AuthMethod); err != nil {
		return nil, nil, err
	}
	endpoint := provider.Endpoint()
	switch row.AuthMethod {
	case "client_secret_basic":
		endpoint.AuthStyle = oauth2.AuthStyleInHeader
	case "client_secret_post", "none":
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	default:
		return nil, nil, ErrOIDCIdentityInvalid
	}
	return provider, &oauth2.Config{ClientID: row.ClientID, ClientSecret: secret, RedirectURL: s.CallbackURL(row.ID), Endpoint: endpoint, Scopes: strings.Fields(row.Scopes)}, nil
}
