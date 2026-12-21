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
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net"
	"os"
	"path"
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
var networkAlias = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var configurationReference = regexp.MustCompile(`^[a-f0-9]{64}$`)

// These are supplied by the platform, never inherited from the upload or UI.
func reservedEnvironment(key string) bool {
	if strings.HasPrefix(strings.ToUpper(key), "TIER0_") {
		return true
	}
	switch strings.ToUpper(key) {
	case "HOST", "HOSTNAME", "PORT", "APP_ID", "APP_BASE_PATH", "VITE_BASE_PATH", "NEXT_PUBLIC_BASE_PATH", "TIER0_APP_ID", "TIER0_UNS_APP_ID", "TIER0_RUNTIME", "TIER0_API_KEY", "TIER0_API_HOST", "DATABASE_URL", "DB_SCHEMA", "TIER0_PROJECT_ID", "TIER0_MQTT_HOST", "TIER0_MQTT_PORT", "NODE_ENV", "NODE_OPTIONS", "NODE_PATH", "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES":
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
				if !networkAlias.MatchString(label) {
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
	if c.NetworkAlias != "" && (!networkAlias.MatchString(c.NetworkAlias) || !strings.ContainsAny(c.NetworkAlias, "abcdefghijklmnopqrstuvwxyz") || strings.HasPrefix(c.NetworkAlias, "tier0-") || strings.HasPrefix(c.NetworkAlias, "enterprise-") || strings.HasPrefix(c.NetworkAlias, "app-")) {
		return nil, invalidRequest("App network alias is invalid or reserved")
	}
	if len(c.Environment) > 200 || len(c.Volumes) > 50 {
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
	size := 0
	present := map[string]bool{}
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
		if v.Value == nil {
			old, ok := prior[v.Scope+"/"+v.Key]
			if ok && old.Secret {
				v.Value = old.Value
			} else {
				matches := 0
				for _, candidate := range prior {
					if candidate.Key == v.Key && candidate.Secret {
						matches++
						v.Value = candidate.Value
					}
				}
				if matches > 1 {
					return nil, invalidRequest("Provide a new secret value when merging variable scopes: " + v.Key)
				}
			}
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
	c.Volumes = append([]Volume{}, input.Volumes...)
	for i := range c.Volumes {
		v := &c.Volumes[i]
		v.HostPath, v.ContainerPath = strings.TrimSpace(v.HostPath), strings.TrimSpace(v.ContainerPath)
		if !path.IsAbs(v.HostPath) || !path.IsAbs(v.ContainerPath) || path.Clean(v.HostPath) != v.HostPath || path.Clean(v.ContainerPath) != v.ContainerPath || strings.ContainsAny(v.HostPath+v.ContainerPath, "\x00\r\n") || len(v.HostPath) > 4096 || len(v.ContainerPath) > 4096 {
			return nil, invalidRequest(fmt.Sprintf("Invalid absolute mount path at row %d", i+1))
		}
		for _, reserved := range []string{"/", "/proc", "/sys", "/dev", "/usr", "/usr/local/bin", "/usr/local/lib/node_modules", "/bin", "/sbin", "/lib", "/lib64", "/etc"} {
			if v.ContainerPath == reserved || reserved != "/" && strings.HasPrefix(v.ContainerPath, reserved+"/") {
				return nil, invalidRequest(fmt.Sprintf("Reserved application mount path at row %d", i+1))
			}
		}
		for j := 0; j < i; j++ {
			other := c.Volumes[j].ContainerPath
			if v.ContainerPath == other || strings.HasPrefix(v.ContainerPath, other+"/") || strings.HasPrefix(other, v.ContainerPath+"/") {
				return nil, invalidRequest("Overlapping application mount targets")
			}
		}
	}
	sort.Slice(c.Volumes, func(i, j int) bool { return c.Volumes[i].ContainerPath < c.Volumes[j].ContainerPath })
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
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	aead, key, err := s.configurationCipher()
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(appID + "\x00"))
	_, _ = mac.Write(raw)
	ref := hex.EncodeToString(mac.Sum(nil))
	name, err := s.configurationPath(appID, ref)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(name); err == nil {
		if _, err := s.configurationForRef(ref, appID); err != nil {
			return "", err
		}
		return ref, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	encrypted := aead.Seal(nonce, nonce, raw, []byte(appID+"/"+ref))
	dir := filepath.Dir(name)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil || !privatefs.IsPrivate(dir, info) {
		return "", errors.New("App configuration directory permissions invalid")
	}
	file, err := os.CreateTemp(dir, "configuration-*.tmp")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	if _, err = file.Write(encrypted); err != nil {
		file.Close()
		return "", err
	}
	if err = file.Sync(); err != nil {
		file.Close()
		return "", err
	}
	if err = file.Close(); err != nil {
		return "", err
	}
	if err = os.Rename(file.Name(), name); err != nil {
		return "", err
	}
	if err = privatefs.SyncDir(dir); err != nil {
		return "", err
	}
	return ref, nil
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
	supported := false
	if provider, ok := any(s).(interface{ ContainerSupported() bool }); ok {
		supported = provider.ContainerSupported()
	}
	result := map[string]any{"container": supported, "environment": true, "access": s.accessCapabilities()}
	if !supported {
		result["reasonCode"] = "APP_CONTAINER_RUNTIME_UNAVAILABLE"
	}
	return result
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
	return map[string]any{"configuration": maskedConfiguration(b.Configuration), "capabilities": m.runtime.configurationCapabilities()}, nil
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
		previous.Name, previous.Description = header.Name, header.Description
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
	if (len(configuration.Volumes) > 0 || configuration.NetworkAlias != "") && !m.runtime.ContainerSupported() {
		return invalidRequest("App container runtime is unavailable for mounts or network aliases")
	}
	if validator, ok := any(m.runtime).(interface {
		ValidateConfiguration(context.Context, string, *DeploymentConfiguration) error
	}); ok {
		if err = validator.ValidateConfiguration(ctx, request.AppID, configuration); err != nil {
			return err
		}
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
