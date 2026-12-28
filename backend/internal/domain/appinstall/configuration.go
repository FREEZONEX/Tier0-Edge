package appinstall

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	"backend/internal/domain/common"
	"backend/internal/domain/unsv2"
	"backend/internal/infra/privatefs"
	"backend/internal/repo"
	"github.com/google/uuid"
)

// Values are pointers so an omitted secret means retain while an explicit empty
// string remains an intentional value. The wire form never echoes a secret.
type EnvironmentVariable struct {
	Key        string  `json:"key"`
	Value      *string `json:"value,omitempty"`
	Scope      string  `json:"scope"`
	Secret     bool    `json:"secret"`
	Configured bool    `json:"configured,omitempty"`
}
type Volume struct {
	HostPath      string `json:"hostPath"`
	ContainerPath string `json:"containerPath"`
	ReadOnly      bool   `json:"readOnly"`
}
type DeploymentConfiguration struct {
	GeneratedDomains   bool                  `json:"generatedDomains,omitempty"`
	AccessMode         string                `json:"accessMode"`
	Port               int                   `json:"port"`
	Domains            []string              `json:"domains"`
	RemovedEnvironment []string              `json:"removedEnvironment,omitempty"`
	Name               string                `json:"name"`
	Description        string                `json:"description"`
	IconAssetID        string                `json:"iconAssetId"`
	CoverAssetID       string                `json:"coverAssetId"`
	NetworkAlias       string                `json:"networkAlias"`
	Environment        []EnvironmentVariable `json:"environment"`
	Volumes            []Volume              `json:"volumes"`
}

func (c *DeploymentConfiguration) EnvironmentValues(stage string) map[string]string {
	values := map[string]string{}
	if c != nil {
		for _, variable := range c.Environment {
			if variable.Value != nil && (variable.Scope == stage || variable.Scope == "both") {
				values[variable.Key] = *variable.Value
			}
		}
	}
	return values
}

func maskedConfiguration(c *DeploymentConfiguration) *DeploymentConfiguration {
	if c == nil {
		return nil
	}
	result := *c
	result.RemovedEnvironment = nil
	result.GeneratedDomains = false
	if result.AccessMode == "" {
		result.AccessMode = "path"
	}
	result.Domains = append([]string{}, c.Domains...)
	result.Environment = append([]EnvironmentVariable{}, c.Environment...)
	result.Volumes = append([]Volume{}, c.Volumes...)
	for i := range result.Environment {
		result.Environment[i].Configured = result.Environment[i].Value != nil
		if result.Environment[i].Secret {
			result.Environment[i].Value = nil
		}
	}
	return &result
}

var environmentKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
var domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var configurationReference = regexp.MustCompile(`^[a-f0-9]{64}$`)

// These are supplied by the platform, never inherited from the upload or UI.
func reservedEnvironment(key string) bool {
	if strings.HasPrefix(strings.ToUpper(key), "TIER0_") {
		return true
	}
	switch strings.ToUpper(key) {
	case "HOST", "HOSTNAME", "PORT", "APP_ID", "APP_BASE_PATH", "VITE_BASE_PATH", "NEXT_PUBLIC_BASE_PATH", "TIER0_APP_ID", "TIER0_UNS_APP_ID", "TIER0_RUNTIME", "TIER0_API_KEY", "TIER0_API_HOST", "DATABASE_URL", "DB_SCHEMA", "TIER0_PROJECT_ID", "TIER0_MQTT_HOST", "TIER0_MQTT_PORT", "NODE_ENV", "NODE_OPTIONS", "NODE_PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "DYLD_INSERT_LIBRARIES", "NPM_CONFIG_CACHE":
		return true
	}
	return false
}

func normalizeConfiguration(input, previous *DeploymentConfiguration) (*DeploymentConfiguration, error) {
	if input == nil {
		return nil, invalidRequest("App configuration is required")
	}
	c := *input
	if c.AccessMode == "" {
		c.AccessMode = "path"
	}
	switch c.AccessMode {
	case "path":
		c.Port = 0
		c.Domains = []string{}
	case "port":
		if c.Port < 0 || c.Port > 65535 {
			return nil, invalidRequest("Invalid App access port")
		}
		c.Domains = []string{}
	case "subdomain":
		c.Port = 0
		if len(c.Domains) > 20 {
			return nil, invalidRequest("App domain limit exceeded")
		}
		c.Domains = append([]string{}, input.Domains...)
		seen := map[string]bool{}
		for i, value := range c.Domains {
			domain := strings.ToLower(strings.TrimSpace(value))
			if len(domain) > 253 || !strings.Contains(domain, ".") || net.ParseIP(domain) != nil || strings.ContainsAny(domain, "/:*?#@\\\r\n") {
				return nil, invalidRequest("Invalid App domain")
			}
			for _, label := range strings.Split(domain, ".") {
				if !domainLabel.MatchString(label) {
					return nil, invalidRequest("Invalid App domain")
				}
			}
			if seen[domain] {
				return nil, invalidRequest("Duplicate App domain")
			}
			seen[domain] = true
			c.Domains[i] = domain
		}
	default:
		return nil, invalidRequest("Invalid App access mode")
	}
	c.GeneratedDomains = c.AccessMode == "subdomain" && (len(c.Domains) == 0 || previous != nil && previous.GeneratedDomains && slices.Equal(c.Domains, previous.Domains))
	c.Name = strings.TrimSpace(c.Name)
	c.NetworkAlias = strings.TrimSpace(c.NetworkAlias)
	if c.Name == "" || common.ExceedNameLimit(c.Name) || common.ExceedDescLimit(c.Description) {
		return nil, invalidRequest("App name or description is invalid")
	}
	if len(c.Volumes) > 0 || c.NetworkAlias != "" {
		return nil, invalidRequest("Native Node.js Apps do not support mounts or network aliases")
	}
	if len(c.Environment) > 200 {
		return nil, invalidRequest("App configuration exceeds the supported entry limit")
	}
	prior := map[string]EnvironmentVariable{}
	if previous != nil {
		for _, v := range previous.Environment {
			prior[v.Scope+"/"+v.Key] = v
		}
	}
	c.Environment = append([]EnvironmentVariable{}, input.Environment...)
	used := map[string]map[string]bool{"build": {}, "runtime": {}}
	for i := range c.Environment {
		v := &c.Environment[i]
		v.Key = strings.TrimSpace(v.Key)
		if !environmentKey.MatchString(v.Key) || reservedEnvironment(v.Key) {
			return nil, invalidRequest("Invalid or platform-reserved environment variable: " + v.Key)
		}
		if v.Scope != "build" && v.Scope != "runtime" && v.Scope != "both" {
			return nil, invalidRequest("Invalid environment variable scope: " + v.Key)
		}
		for _, scope := range []string{"build", "runtime"} {
			if v.Scope == scope || v.Scope == "both" {
				if used[scope][v.Key] {
					return nil, invalidRequest("Duplicate environment variable: " + v.Key)
				}
				used[scope][v.Key] = true
			}
		}
	}
	// Resolve omitted values only after all declarations are known, regardless of order.
	size := 0
	present := map[string]bool{}
	for i := range c.Environment {
		v := &c.Environment[i]
		if v.Value == nil {
			retained, err := retainPriorEnvironmentSecret(prior, used, *v)
			if err != nil {
				return nil, err
			}
			v.Value = retained
		}
		if v.Value != nil {
			value := *v.Value
			if len(value) > 4096 || strings.ContainsRune(value, 0) {
				return nil, invalidRequest("Environment variable value exceeds the supported format: " + v.Key)
			}
			size += len(v.Key) + len(value)
			v.Value = &value
		}
		v.Configured = false
		present[v.Key] = true
	}
	removed := map[string]bool{}
	if previous != nil {
		for _, key := range previous.RemovedEnvironment {
			removed[key] = true
		}
		for _, variable := range previous.Environment {
			if !present[variable.Key] {
				removed[variable.Key] = true
			}
		}
	}
	c.RemovedEnvironment = nil
	for key := range removed {
		if !present[key] {
			c.RemovedEnvironment = append(c.RemovedEnvironment, key)
		}
	}
	sort.Strings(c.RemovedEnvironment)
	if size > 256*1024 {
		return nil, invalidRequest("Environment configuration exceeds the supported size")
	}
	sort.Slice(c.Environment, func(i, j int) bool {
		if c.Environment[i].Key == c.Environment[j].Key {
			return c.Environment[i].Scope < c.Environment[j].Scope
		}
		return c.Environment[i].Key < c.Environment[j].Key
	})
	c.Volumes = []Volume{}
	return &c, nil
}

func defaultConfiguration(b Bundle) *DeploymentConfiguration {
	if b.Configuration != nil {
		copy := *b.Configuration
		return &copy
	}
	return &DeploymentConfiguration{Name: b.Name, Description: b.Description, Environment: []EnvironmentVariable{}, Volumes: []Volume{}}
}

func (s *Service) configurationCipher() (cipher.AEAD, []byte, error) {
	if len(s.options.ConfigurationKey) < 24 {
		return nil, nil, errors.New("App configuration encryption unavailable")
	}
	key := sha256.Sum256([]byte("tier0/app-configuration/v1\x00" + s.options.ConfigurationKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, nil, err
	}
	aead, err := cipher.NewGCM(block)
	return aead, key[:], err
}
func (s *Service) configurationPath(appID, ref string) (string, error) {
	if _, err := uuid.Parse(appID); err != nil || !configurationReference.MatchString(ref) {
		return "", errors.New("Invalid App configuration identity")
	}
	return filepath.Join(s.options.Root, appID, "configuration", ref+".enc"), nil
}
func (s *Service) saveConfiguration(appID string, c *DeploymentConfiguration) (string, error) {
	ref, _, err := s.saveConfigurationTracked(appID, c)
	return ref, err
}

func (s *Service) saveConfigurationTracked(appID string, c *DeploymentConfiguration) (string, bool, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", false, err
	}
	aead, key, err := s.configurationCipher()
	if err != nil {
		return "", false, err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(appID + "\x00"))
	_, _ = mac.Write(raw)
	ref := hex.EncodeToString(mac.Sum(nil))
	name, err := s.configurationPath(appID, ref)
	if err != nil {
		return "", false, err
	}
	if _, err := os.Lstat(name); err == nil {
		if _, err := s.configurationForRef(ref, appID); err != nil {
			return "", false, err
		}
		return ref, false, nil
	} else if !os.IsNotExist(err) {
		return "", false, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", false, err
	}
	encrypted := aead.Seal(nonce, nonce, raw, []byte(appID+"/"+ref))
	dir := filepath.Dir(name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", false, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !privatefs.IsPrivate(dir, info) {
		return "", false, errors.New("App configuration directory permissions invalid")
	}
	file, err := os.CreateTemp(dir, "configuration-*.tmp")
	if err != nil {
		return "", false, err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(encrypted); err != nil {
		file.Close()
		return "", false, err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return "", false, err
	}
	if err = file.Close(); err != nil {
		return "", false, err
	}
	if err = os.Rename(file.Name(), name); err != nil {
		return "", false, err
	}
	if err = privatefs.SyncDir(dir); err != nil {
		return "", false, err
	}
	return ref, true, nil
}
func (s *Service) removeConfiguration(appID, ref string) error {
	name, err := s.configurationPath(appID, ref)
	if err != nil {
		return err
	}
	if err = os.Remove(name); err != nil && !os.IsNotExist(err) {
		return err
	}
	return privatefs.SyncDir(filepath.Dir(name))
}

func (s *Service) configurationForRef(ref, appID string) (*DeploymentConfiguration, error) {
	name, err := s.configurationPath(appID, ref)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 || !privatefs.IsPrivate(name, info) {
		return nil, errors.New("App configuration file permissions invalid")
	}
	encrypted, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	aead, _, err := s.configurationCipher()
	if err != nil {
		return nil, err
	}
	n := aead.NonceSize()
	if len(encrypted) < n {
		return nil, errors.New("App configuration file invalid")
	}
	raw, err := aead.Open(nil, encrypted[:n], encrypted[n:], []byte(appID+"/"+ref))
	if err != nil {
		return nil, errors.New("App configuration decryption failed")
	}
	var c DeploymentConfiguration
	if json.Unmarshal(raw, &c) != nil {
		return nil, errors.New("App configuration content invalid")
	}
	return &c, nil
}
func (s *Service) loadConfiguration(b *Bundle, appID string) error {
	if b.ConfigurationRef == "" {
		if b.Configuration == nil {
			b.Configuration = defaultConfiguration(*b)
		}
		return nil
	}
	c, err := s.configurationForRef(b.ConfigurationRef, appID)
	if err == nil {
		b.Configuration = c
	}
	return err
}

func (s *Service) configurationCapabilities() map[string]any {
	return map[string]any{
		"container": false, "reasonCode": "APP_CONTAINER_RUNTIME_UNAVAILABLE",
		"environment": true, "access": s.accessCapabilities(),
	}
}

// The asset owner_type column is VARCHAR(32). Base64url preserves all UUID
// bits while fitting the domain prefix and identity into that existing contract.
func appMediaOwnerType(appID string) (string, error) {
	id, err := uuid.Parse(appID)
	if err != nil {
		return "", invalidRequest("Invalid App image owner")
	}
	return "nativeApp/" + base64.RawURLEncoding.EncodeToString(id[:]), nil
}

func (m *Management) validateConfigurationAssets(ctx context.Context, appID string, c, previous *DeploymentConfiguration) error {
	ownerType, err := appMediaOwnerType(appID)
	if err != nil {
		return err
	}
	actor, _ := contextx.SubjectFrom(ctx)
	old := map[string]bool{}
	if previous != nil {
		old[previous.IconAssetID] = true
		old[previous.CoverAssetID] = true
	}
	for _, id := range []string{c.IconAssetID, c.CoverAssetID} {
		if id == "" {
			continue
		}
		numeric, err := strconv.ParseInt(id, 10, 64)
		if err != nil || numeric <= 0 {
			return invalidRequest("Invalid App image asset")
		}
		item, reader, _, err := m.assets.Open(ctx, numeric)
		if err != nil {
			return err
		}
		if item.SizeBytes > 20<<20 {
			reader.Close()
			return invalidRequest("App image exceeds 20MB")
		}
		if item.CreatedBy != actor.UserID && !old[id] {
			reader.Close()
			return forbiddenRequest("App image must belong to the current user")
		}
		config, format, decodeErr := image.DecodeConfig(io.LimitReader(reader, 20<<20))
		reader.Close()
		if decodeErr != nil || config.Width < 1 || config.Height < 1 || format != "png" && format != "jpeg" {
			return invalidRequest("App image must be PNG or JPEG")
		}
		_, boundErr := repo.NewAssetRepo(ctx).GetAssetFileByOwner(ctx, numeric, ownerType, 0)
		if boundErr != nil && !errors.Is(boundErr, repo.ErrNotFound) {
			return boundErr
		}
		if errors.Is(boundErr, repo.ErrNotFound) {
			if _, err = m.assets.Bind(ctx, asset.BindCommand{FileID: numeric, OwnerType: ownerType, OwnerID: 0, PermissionKey: "uns.app.manage", UserID: actor.UserID}); err != nil {
				return err
			}
		}
	}
	return nil
}
func (m *Management) Configuration(ctx context.Context, appID string) (map[string]any, error) {
	if !sessionPermission(ctx, "uns.app.manage") {
		return nil, forbiddenRequest("App management permission required")
	}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if err != nil {
		return nil, err
	}
	b, err := m.installedBundle(row)
	if err != nil {
		return nil, err
	}
	if err = m.runtime.loadConfiguration(&b, appID); err != nil {
		return nil, err
	}
	definition, err := repo.NewUnsMetaRepo(ctx).Get(ctx, appID, false, "app")
	if err != nil {
		return nil, err
	}
	var header commonAppHeader
	if json.Unmarshal(definition.Data, &header) != nil {
		return nil, errors.New("App definition invalid")
	}
	b.Configuration.Name, b.Configuration.Description = header.Name, header.Description
	return map[string]any{"configuration": maskedConfiguration(b.Configuration), "capabilities": m.runtime.configurationCapabilities(), "revision": row.Revision}, nil
}

type commonAppHeader struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

func (m *Management) prepareInstallConfiguration(ctx context.Context, request *InstallRequest) error {
	// Earlier internal callers have no deployment form or configuration key.
	// Their zero-value contract remains valid until they submit explicit settings.
	if request.Configuration == nil && len(m.runtime.options.ConfigurationKey) < 24 {
		return nil
	}
	filename, err := m.snapshot(ctx, request.FileID)
	if err != nil {
		return err
	}
	defer os.Remove(filename)
	bundle, err := InspectBundle(filename)
	if err != nil {
		return err
	}
	previous := (*DeploymentConfiguration)(nil)
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, request.AppID)
	if err == nil && row.ReleaseID != "" {
		old, e := m.installedBundle(row)
		if e != nil {
			return e
		}
		if e = m.runtime.loadConfiguration(&old, request.AppID); e != nil {
			return e
		}
		previous = old.Configuration
		definition, e := repo.NewUnsMetaRepo(ctx).Get(ctx, request.AppID, false, "app")
		if e != nil {
			return e
		}
		var header commonAppHeader
		if json.Unmarshal(definition.Data, &header) != nil {
			return errors.New("App definition invalid")
		}
		if request.MCP != nil {
			// A code deployment must not rewrite the existing App definition or its grants.
			previous.Name, previous.Description = header.Name, header.Description
		} else {
			previous.Name, previous.Description = bundle.Name, bundle.Description
		}
	} else if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return err
	}
	if previous == nil {
		previous = defaultConfiguration(bundle)
		m.runtime.initialAccess(request.AppID, previous)
	} else {
		baseline := *previous
		baseline.Environment = append([]EnvironmentVariable{}, previous.Environment...)
		mergeDeclaredEnvironment(&baseline, defaultConfiguration(bundle))
		previous = &baseline
	}
	input := request.Configuration
	if input == nil {
		input = previous
		if input == nil {
			input = defaultConfiguration(bundle)
		}
		if input.AccessMode == "port" && m.runtime.options.AccessGateway != nil && !m.runtime.options.AccessGateway.PortModeEnabled() {
			copy := *input
			copy.AccessMode = "path"
			copy.Port = 0
			input = &copy
		}
	}
	if input.AccessMode == "" {
		copy := *input
		copy.AccessMode = previous.AccessMode
		copy.Port = previous.Port
		copy.Domains = append([]string{}, previous.Domains...)
		if copy.AccessMode == "port" && m.runtime.options.AccessGateway != nil && !m.runtime.options.AccessGateway.PortModeEnabled() {
			copy.AccessMode = "path"
			copy.Port = 0
		}
		input = &copy
	}
	configuration, err := normalizeConfiguration(input, previous)
	if err != nil {
		return err
	}
	if err = m.runtime.validateAccess(ctx, request.AppID, configuration); err != nil {
		return err
	}
	if err = m.validateConfigurationAssets(ctx, request.AppID, configuration, previous); err != nil {
		return err
	}
	request.ConfigurationRef, err = m.runtime.saveConfiguration(request.AppID, configuration)
	request.Configuration = nil
	return err
}

// Presentation changes apply after a healthy candidate is committed, so a
// rejected build or startup retains the running App's displayed metadata.
func (m *Management) applyConfigurationDetails(ctx context.Context, appID string, c *DeploymentConfiguration, expectedRevision ...int64) error {
	if c == nil {
		return nil
	}
	return metadataTransaction(ctx, func(txctx context.Context) error {
		row, err := repo.NewUnsMetaRepo(txctx).Get(txctx, appID, false, "app")
		if err != nil {
			return err
		}
		if len(expectedRevision) > 0 && row.Revision != expectedRevision[0] {
			return repo.ErrConflict
		}
		var data unsv2.AppData
		if json.Unmarshal(row.Data, &data) != nil {
			return errors.New("App definition invalid")
		}
		if data.Name == c.Name && data.Description == c.Description {
			return nil
		}
		data.Name, data.Description = c.Name, c.Description
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		_, err = m.uns.Apply(txctx, unsv2.Batch{Mode: "sync", Items: []unsv2.Change{{OpID: "app", Action: "meta.replace", Kind: "app", ID: unsv2.Identity{ID: appID}, ExpectedRevision: row.Revision, Data: raw}}})
		return err
	})
}

// retainPriorEnvironmentSecret keeps write-only secrets scoped safely when Value is omitted:
//   - build-only secrets never copy into runtime (and vice versa);
//   - scope="both" covers runtime and build, and widening a single-scope secret to "both"
//     still requires Secret=true (and fails when both build and runtime secrets exist);
//   - existing secrets can never be downgraded to plaintext (Secret=false) without supplying a new value.
func retainPriorEnvironmentSecret(prior map[string]EnvironmentVariable, used map[string]map[string]bool, v EnvironmentVariable) (*string, error) {
	old, ok := prior[v.Scope+"/"+v.Key]
	if !ok && v.Scope != "both" {
		// A new declaration is a move only if its old stage was removed.
		for stage, keys := range used {
			from := prior[stage+"/"+v.Key]
			if !keys[v.Key] && from.Secret && from.Value != nil {
				return nil, invalidRequest("Provide a new secret value when moving between build and runtime: " + v.Key)
			}
		}
	}
	if !ok || !old.Secret {
		if v.Scope != "both" {
			old, ok = prior["both/"+v.Key]
		} else {
			b, r := prior["build/"+v.Key], prior["runtime/"+v.Key]
			if b.Secret && r.Secret {
				return nil, invalidRequest("Provide a new secret value when merging variable scopes: " + v.Key)
			}
			if b.Secret {
				old, ok = b, true
			} else if r.Secret {
				old, ok = r, true
			}
		}
	}
	if !ok || !old.Secret {
		return nil, nil
	}
	if !v.Secret {
		return nil, invalidRequest("Secret environment variables must remain secret: " + v.Key)
	}
	return old.Value, nil
}
