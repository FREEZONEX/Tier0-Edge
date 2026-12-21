package cluster

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	domainlicense "backend/internal/domain/license"
	"backend/internal/fleetprotocol"

	"github.com/google/uuid"
)

var (
	ErrOnboardScope   = errors.New("ONBOARD_SCOPE_MISMATCH")
	ErrOnboardBinding = errors.New("ONBOARD_BINDING_CONFLICT")
)

// OnboardScope records the authenticated Cloud credential's target. It contains
// no credential and is committed atomically with the existing connection job.
type OnboardScope struct {
	CloudOrigin string `json:"cloudOrigin"`
	WorkspaceID string `json:"workspaceId"`
	NodeID      string `json:"nodeId"`
}

type OnboardConnectionRequest struct {
	OnboardScope
	AccessToken   string `json:"accessToken"`
	WorkspaceName string `json:"workspaceName,omitempty"`
	NodeName      string `json:"nodeName,omitempty"`
}

// DesktopWorkspace is display metadata from the authenticated authorization grant.
type DesktopWorkspace struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	NodeName string `json:"nodeName,omitempty"`
}

func (s *Service) NativeDesktopWorkspace() (workspace DesktopWorkspace, center, nodeID string) {
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	job, err := s.loadConnectionSwitch()
	if err != nil || job.State == "cancelled" || job.DesktopWorkspace == nil {
		return DesktopWorkspace{}, "", ""
	}
	return *job.DesktopWorkspace, job.CenterURL, job.NodeID
}

type OnboardIdentity struct {
	InstallationID string `json:"installationId"`
	KeyID          string `json:"keyId"`
	PublicKey      string `json:"publicKey"`
}

type OnboardFailure struct {
	Code string `json:"code"`
}
type OnboardStatus struct {
	InstallationID string          `json:"installationId"`
	KeyID          *string         `json:"keyId"`
	Bound          bool            `json:"bound"`
	Phase          string          `json:"phase"`
	CloudOrigin    *string         `json:"cloudOrigin"`
	WorkspaceID    *string         `json:"workspaceId"`
	NodeID         *string         `json:"nodeId"`
	Failure        *OnboardFailure `json:"failure"`
}

// ValidateOnboardOrigin accepts an explicit HTTPS origin, not an arbitrary URL.
func ValidateOnboardOrigin(origin string) error {
	if validateFleetEnrollmentEndpoint(origin) != nil {
		return ErrOnboardScope
	}
	u, err := url.Parse(origin)
	if err != nil || u.Path != "" || origin != strings.TrimSpace(origin) {
		return ErrOnboardScope
	}
	return nil
}

func (s *Service) OnboardIdentity(ctx context.Context) (OnboardIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	identity, err := s.fleetIdentity()
	if err != nil {
		return OnboardIdentity{}, err
	}
	private, err := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	if err != nil || len(private) != ed25519.PrivateKeySize {
		return OnboardIdentity{}, ErrInvalid
	}
	public := ed25519.PrivateKey(private).Public().(ed25519.PublicKey)
	return OnboardIdentity{identity.InstallationID, digest(public), base64.RawURLEncoding.EncodeToString(public)}, nil
}

func validateOnboardCredential(req OnboardConnectionRequest, origin string) error {
	if ValidateOnboardOrigin(origin) != nil || req.CloudOrigin != origin {
		return ErrOnboardScope
	}
	if req.WorkspaceID == "" || req.NodeID == "" || len(req.WorkspaceID) > 128 || len(req.NodeID) > 128 || strings.ContainsAny(req.WorkspaceID+req.NodeID, "&/\\ \t\r\n") {
		return ErrInvalid
	}
	token, err := fleetprotocol.ParseConnectionToken(req.AccessToken)
	if err != nil {
		return ErrInvalid
	}
	parts := strings.Split(token.ClientID, "&")
	if token.CenterType != "cloud" || token.HTTPBaseURL != origin || strings.TrimRight(token.NetworkBootstrapURL, "/") != origin || token.NodeID != req.NodeID || len(parts) != 2 || parts[0] != req.WorkspaceID || parts[1] == "" || token.AuthID != parts[1] || token.Username != token.ClientID+"&edgeNode" {
		return ErrOnboardScope
	}
	return nil
}

func (s *Service) OnboardConnect(ctx context.Context, req OnboardConnectionRequest) (*OnboardStatus, error) {
	if service := domainlicense.Default(); service != nil && service.IsHost() {
		return nil, ErrHostCannotConnect
	}
	if s.localAgent == nil {
		return nil, ErrFleetAgentNotConfigured
	}
	if err := validateOnboardCredential(req, s.cfg.OnboardCloudOrigin); err != nil {
		return nil, err
	}
	if _, err := s.requestConnectionSwitchScoped(ctx, req.AccessToken, &req.OnboardScope); err != nil {
		return nil, err
	}
	// Accepted means persisted, not registered. Status independently verifies the
	// actual installation, current registration and live business connection.
	return s.OnboardStatus(ctx)
}

// ConnectNativeDesktop accepts credentials exchanged with the configured Cloud
// web app. Explicit desktop reconnect follows the same rules as manual entry.
func (s *Service) ConnectNativeDesktop(ctx context.Context, req OnboardConnectionRequest, claimID string) error {
	id, err := uuid.Parse(claimID)
	if err != nil || id == uuid.Nil {
		return ErrInvalid
	}
	origin := s.cfg.OnboardCloudOrigin
	if origin == "" {
		origin = req.CloudOrigin
	}
	if err := validateOnboardCredential(req, origin); err != nil {
		return err
	}
	if s.localAgent == nil {
		return ErrFleetAgentNotConfigured
	}
	name := strings.TrimSpace(req.WorkspaceName)
	if len(name) > 512 {
		return ErrInvalid
	}
	nodeName := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, req.NodeName))
	if len(nodeName) > 512 {
		nodeName = ""
	}
	_, err = s.requestConnectionSwitchWithMode(ctx, req.AccessToken, nil, id.String(), &DesktopWorkspace{
		ID: req.WorkspaceID, Name: name, NodeName: nodeName,
	})
	return err
}

func (s *Service) NativeDesktopClaimID(ctx context.Context) (string, error) {
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	job, err := s.loadConnectionSwitch()
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if job.DesktopClaimID != "" {
		return job.DesktopClaimID, nil
	}
	identity, err := s.OnboardIdentity(ctx)
	return identity.InstallationID, err
}

func (s *Service) NativeDesktopConnected(ctx context.Context) (bool, error) {
	if s.localAgent == nil {
		return false, ErrFleetAgentNotConfigured
	}
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	return s.nativeDesktopConnectedLocked(ctx)
}

func (s *Service) nativeDesktopConnectedLocked(ctx context.Context) (bool, error) {
	status, err := s.localAgent.Status(ctx)
	if err != nil {
		return false, err
	}
	if status == nil {
		return false, ErrFleetAgentUnavailable
	}
	job, err := s.loadConnectionSwitch()
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	switching := job.Token != "" && job.State != "ready" && job.State != "cancelled"
	return status.ConnectionState == fleetprotocol.ConnectionConnected ||
		status.ConnectionState == fleetprotocol.ConnectionConnecting ||
		status.ConnectionState == fleetprotocol.ConnectionStandby ||
		switching, nil
}

// Called with connectionMu held, including against normal UI connection changes.
func (s *Service) checkOnboardBinding(scope OnboardScope) error {
	job, err := s.loadConnectionSwitch()
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && job.State != "cancelled" {
		if job.NodeID != scope.NodeID || job.CenterURL != scope.CloudOrigin || job.OnboardScope != nil && *job.OnboardScope != scope {
			return ErrOnboardBinding
		}
	}
	raw, err := os.ReadFile(filepath.Join(s.cfg.IdentityDir, "connection.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var active fleetCenterRegistration
	if json.Unmarshal(raw, &active) != nil {
		return ErrInvalid
	}
	if active.CenterURL != scope.CloudOrigin || active.NodeID != scope.NodeID {
		return ErrOnboardBinding
	}
	return nil
}

func (s *Service) OnboardStatus(ctx context.Context) (*OnboardStatus, error) {
	identity, err := s.OnboardIdentity(ctx)
	if err != nil {
		return nil, err
	}
	s.connectionMu.Lock()
	defer s.connectionMu.Unlock()
	job, err := s.loadConnectionSwitch()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	current, err := s.CollaborationCurrent(ctx)
	if err != nil {
		return nil, err
	}
	state, ok := current.(map[string]any)
	if !ok {
		return nil, ErrInvalid
	}
	return projectOnboardStatus(identity, job, state), nil
}

func projectOnboardStatus(identity OnboardIdentity, job fleetConnectionSwitch, state map[string]any) *OnboardStatus {
	result := &OnboardStatus{InstallationID: identity.InstallationID, KeyID: &identity.KeyID, Phase: "unbound"}
	connection, _ := state["connection"].(map[string]any)
	if job.OnboardScope == nil {
		if connection != nil || job.NodeID != "" && job.State != "cancelled" {
			result.Phase, result.Failure = "failed", &OnboardFailure{"ONBOARD_BINDING_CONFLICT"}
		}
		return result
	}
	scope := *job.OnboardScope
	result.CloudOrigin, result.WorkspaceID, result.NodeID = &scope.CloudOrigin, &scope.WorkspaceID, &scope.NodeID
	result.Phase = "connecting"
	if job.CenterURL != scope.CloudOrigin || job.NodeID != scope.NodeID || state["installationId"] != identity.InstallationID || state["keyId"] != identity.KeyID || connection != nil && (connection["centerUrl"] != scope.CloudOrigin || connection["nodeId"] != scope.NodeID || connection["keyId"] != identity.KeyID) {
		result.Phase, result.Failure = "failed", &OnboardFailure{"ONBOARD_BINDING_CONFLICT"}
	} else if job.State == "cancelled" {
		result.Phase, result.Failure = "failed", &OnboardFailure{"ONBOARD_CANCELLED"}
	} else if job.ErrorCode != "" {
		result.Phase, result.Failure = "failed", &OnboardFailure{"ONBOARD_CLOUD_UNAVAILABLE"}
	} else if job.State == "ready" {
		if state["registrationStatus"] == "registered" && state["businessStatus"] == "available" && connection != nil {
			result.Bound, result.Phase = true, "bound"
		} else {
			result.Phase, result.Failure = "failed", &OnboardFailure{"ONBOARD_CLOUD_UNAVAILABLE"}
		}
	}
	return result
}
