package appinstall

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/privatefs"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

type Credentials struct {
	root    string
	baseURL string
	aead    cipher.AEAD
	uns     *unsv2.Service
}

// Revoke is restricted to the exact persisted App credential; management
// permission is checked before this internal lifecycle operation is called.
func (c *Credentials) Revoke(ctx context.Context, id string) error {
	value, err := c.read(id)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	keyID, err := strconv.ParseInt(value.KeyID, 10, 64)
	if err != nil || keyID <= 0 {
		return errors.New("invalid saved App credential identity")
	}
	err = repo.NewAPIKeyRepo(ctx).DeleteAppDataKey(ctx, keyID, value.OwnerID, id)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return err
	}
	name, err := c.path(id)
	if err != nil {
		return err
	}
	return os.Remove(name)
}

type appCredential struct {
	KeyID   string `json:"keyId"`
	AppID   string `json:"appId"`
	OwnerID int64  `json:"ownerId"`
	Key     string `json:"apiKey"`
}

func NewCredentials(root, secret, baseURL string, uns *unsv2.Service) (*Credentials, error) {
	if !filepath.IsAbs(root) || len(secret) < 24 || uns == nil {
		return nil, errors.New("native App credential configuration unavailable")
	}
	key := sha256.Sum256([]byte("tier0/native-app/credential/v1\x00" + secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Credentials{root: root, baseURL: baseURL, aead: aead, uns: uns}, nil
}
func (c *Credentials) path(id string) (string, error) {
	if _, err := uuid.Parse(id); err != nil {
		return "", errors.New("invalid native App identity")
	}
	return filepath.Join(c.root, id, "credential.enc"), nil
}
func (c *Credentials) read(id string) (appCredential, error) {
	var result appCredential
	name, err := c.path(id)
	if err != nil {
		return result, err
	}
	info, err := os.Lstat(name)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() || info.Size() > 65536 || !privatefs.IsPrivate(name, info) {
		return result, errors.New("native App credential file permissions invalid")
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return result, err
	}
	n := c.aead.NonceSize()
	if len(data) < n {
		return result, errors.New("native App credential file invalid")
	}
	plain, err := c.aead.Open(nil, data[:n], data[n:], []byte(id))
	if err != nil {
		return result, errors.New("native App credential decryption failed")
	}
	if json.Unmarshal(plain, &result) != nil || result.AppID != id || result.Key == "" {
		return result, errors.New("native App credential identity mismatch")
	}
	return result, nil
}
func (c *Credentials) Ensure(ctx context.Context, id string) error {
	name, err := c.path(id)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(name); err == nil {
		_, key, err := c.validate(ctx, id)
		if err != nil {
			return err
		}
		heal, err := c.canHealNativeWriteScope(ctx, id, key, true)
		if err != nil {
			return err
		}
		if heal {
			return c.issue(ctx, id, true, true)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	return c.issue(ctx, id, false, false)
}

// HealNativeWriteScope upgrades a stopped/failed native App's pre-existing
// credential when it lacks uns.write (or safely rebuilds a missing credential
// file) if the caller is an authenticated platform credential manager. Callers
// MUST hold the per-app runtime lock (e.g. via Service.StartWithPrepare) so
// live or concurrently starting processes can never observe a revoked key.
func (c *Credentials) HealNativeWriteScope(ctx context.Context, id string) error {
	name, err := c.path(id)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(name); os.IsNotExist(err) {
		rebuild, checkErr := c.canHealNativeAppState(ctx, id, false, false)
		if checkErr != nil || !rebuild {
			return checkErr
		}
		return c.issue(ctx, id, false, false)
	} else if err != nil {
		return err
	}
	_, key, err := c.validate(ctx, id)
	if err != nil {
		return err
	}
	heal, err := c.canHealNativeWriteScope(ctx, id, key, false)
	if err != nil || !heal {
		return err
	}
	return c.issue(ctx, id, true, true)
}

func (c *Credentials) canHealNativeWriteScope(ctx context.Context, id string, key repo.APIKeyValidation, allowActiveOperation bool) (bool, error) {
	if slices.Contains(key.ResourceKeys, "uns.write") {
		return false, nil
	}
	return c.canHealNativeAppState(ctx, id, allowActiveOperation, true)
}

func (c *Credentials) canHealNativeAppState(ctx context.Context, id string, allowActiveOperation, requireWriteResource bool) (bool, error) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.AuthType != "session" || subject.APIKeyID != 0 || subject.APIKeyAppID != "" || subject.MCPRestricted || subject.FleetTask != nil {
		return false, nil
	}
	if !contextx.HasResource(subject, "uns.app.manage") || !contextx.HasResource(subject, "uns.app.credentials") {
		return false, nil
	}
	if requireWriteResource && !contextx.HasResource(subject, "uns.write") {
		return false, nil
	}
	inst, err := repo.NewAppInstallationRepo(ctx).Get(ctx, id)
	if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return false, err
	}
	if err == nil {
		if inst.Stage == "uninstalled" {
			return false, nil
		}
		if !allowActiveOperation && inst.OperationID != "" {
			return false, nil
		}
		// Never rotate or revoke credentials while a release is running,
		// starting, or in any non-quiescent state.
		if inst.ReleaseID != "" && inst.Status != "stopped" && inst.Status != "failed" {
			return false, nil
		}
	}
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
	if err != nil {
		if errors.Is(err, repo.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	var app unsv2.AppData
	if row.MountID != nil || json.Unmarshal(row.Data, &app) != nil || app.SchemaVersion != 1 || app.Status == "disabled" || !unsv2.IsNativeAppEntry(row.ID, app) {
		return false, nil
	}
	return true, nil
}

// Refresh rotates only a stopped installation. Management serializes this with
// install/start/stop; ordinary Ensure deliberately keeps the existing snapshot.
func (c *Credentials) Refresh(ctx context.Context, id string) error {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.AuthType != "session" || subject.APIKeyID != 0 || subject.APIKeyAppID != "" || subject.MCPRestricted || subject.FleetTask != nil || !contextx.HasResource(subject, "uns.app.manage") || !contextx.HasResource(subject, "uns.app.credentials") {
		return forbiddenRequest("App credential refresh requires a platform credential manager")
	}
	if _, err := c.path(id); err != nil {
		return err
	}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, id)
	if err != nil {
		return err
	}
	if row.ReleaseID == "" || row.Stage == "uninstalled" || row.OperationID != "" || row.Status != "stopped" || row.DesiredState != "stopped" {
		return invalidRequest("stop the installed App before refreshing its credentials")
	}
	if _, err := c.read(id); err != nil && !os.IsNotExist(err) {
		return err
	}
	return c.issue(ctx, id, true, false)
}

func (c *Credentials) issue(ctx context.Context, id string, replace, requireWriteScope bool) error {
	name, err := c.path(id)
	if err != nil {
		return err
	}
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.UserID == 0 {
		return errors.New("App credential issuance requires an authenticated platform user")
	}
	if subject.AuthType != "session" {
		run := mcpRunFrom(ctx)
		if run == nil || run.appID != id || replace || run.refresh(ctx) != nil {
			return forbiddenRequest("App credential issuance is not authorized")
		}
		// A deployment is not consent to lend the caller's other data grants.
		// appKeyCreate also intersects this ceiling with the live grant.
		subject.ResourceKeys = map[string]struct{}{"uns.read": {}, "uns.app.manage": {}, "uns.app.credentials": {}}
		ctx = contextx.WithSubject(ctx, subject)
	}
	var hasPrevious bool
	var previousKeyID int64
	var previousOwnerID int64
	if replace {
		previous, readErr := c.read(id)
		if readErr == nil {
			keyID, parseErr := strconv.ParseInt(previous.KeyID, 10, 64)
			if parseErr != nil || keyID <= 0 {
				return errors.New("invalid saved App credential identity")
			}
			hasPrevious = true
			previousKeyID = keyID
			previousOwnerID = previous.OwnerID
		} else if !os.IsNotExist(readErr) {
			return readErr
		}
	}
	// Names are unique even after soft deletion; every issuance has its own ID.
	request, _ := json.Marshal(unsv2.AppKeyRequest{AppID: id, Name: "native-" + uuid.NewString()})
	value, err := c.uns.Execute(ctx, "appKeyCreate", request)
	if err != nil {
		return err
	}
	created, ok := value.(unsv2.AppKeyCreated)
	if !ok {
		return errors.New("App credential response invalid")
	}
	saved := false
	defer func() {
		if !saved {
			// Cleanup is tied to the exact candidate we just created, including
			// cancellation, rename failure, or no-op write-scope healing.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			keyID, _ := strconv.ParseInt(created.KeyID, 10, 64)
			_ = repo.NewAPIKeyRepo(cleanup).DeleteAppDataKey(cleanup, keyID, subject.UserID, id)
		}
	}()
	// When healing specifically for missing uns.write, abort without touching
	// the persisted credential if the issuer's live authority cannot grant it.
	if requireWriteScope && !slices.Contains(created.ResourceKeys, "uns.write") {
		return nil
	}
	plain, err := json.Marshal(appCredential{KeyID: created.KeyID, AppID: id, OwnerID: subject.UserID, Key: created.APIKey})
	if err != nil {
		return err
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	encrypted := c.aead.Seal(nonce, nonce, plain, []byte(id))
	dir := filepath.Dir(name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !privatefs.IsPrivate(dir, info) {
		return errors.New("native App credential directory permissions invalid")
	}
	file, err := os.CreateTemp(dir, "credential-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(encrypted); err != nil {
		file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	// Strictly Write-Rename-Then-Revoke: durably replace the credential file
	// before revoking the previous key so a rename failure never destroys the
	// last working credential (the defer revokes only the new candidate key).
	if err = os.Rename(file.Name(), name); err != nil {
		return err
	}
	saved = true
	if err = privatefs.SyncDir(dir); err != nil {
		return err
	}
	if hasPrevious {
		revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if revokeErr := repo.NewAPIKeyRepo(revokeCtx).DeleteAppDataKey(revokeCtx, previousKeyID, previousOwnerID, id); revokeErr != nil && !errors.Is(revokeErr, repo.ErrNotFound) {
			logx.WithContext(ctx).Errorf("failed to revoke superseded native App credential keyId=%d appId=%s: %v", previousKeyID, id, revokeErr)
		}
	}
	return nil
}
func (c *Credentials) validate(ctx context.Context, id string) (appCredential, repo.APIKeyValidation, error) {
	value, err := c.read(id)
	if err != nil {
		return appCredential{}, repo.APIKeyValidation{}, err
	}
	key, err := repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, value.Key)
	if err != nil || key.AppID != id || key.OwnerID != value.OwnerID || key.UsageType != repo.APIKeyUsageAppData {
		return appCredential{}, repo.APIKeyValidation{}, errors.New("native App credential is unavailable or revoked")
	}
	if run := mcpRunFrom(ctx); run != nil {
		subject, _ := contextx.SubjectFrom(ctx)
		if (!run.admin && key.OwnerID != subject.UserID) || !run.allowsRuntimeKey(key.ResourceKeys) {
			return appCredential{}, repo.APIKeyValidation{}, forbiddenRequest("Use the App page to review existing credentials")
		}
	}
	return value, key, nil
}

// Never lend a broader key to an MCP installation. A page installation can
// keep its default App-scoped permissions, without issuing or rotating a key.
func (r *mcpRun) allowsRuntimeKey(resources []string) bool {
	if !r.admin || r.installOwner != "" {
		return slices.Equal(resources, []string{"uns.read"})
	}
	for _, resource := range resources {
		switch resource {
		case "uns.read", "uns.write", "uns.delete":
		default:
			if !slices.Contains(unsv2.CloudAppPlatformPermissions(), resource) {
				return false
			}
		}
	}
	return slices.Contains(resources, "uns.read")
}

func (c *Credentials) Environment(ctx context.Context, id string) (map[string]string, error) {
	value, _, err := c.validate(ctx, id)
	if err != nil {
		return nil, err
	}
	return map[string]string{"TIER0_API_KEY": value.Key, "TIER0_API_HOST": c.baseURL, "TIER0_UNS_APP_ID": id}, nil
}
