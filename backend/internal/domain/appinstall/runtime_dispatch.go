package appinstall

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"backend/internal/appruntime"
	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	containerapi "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	dockerclient "github.com/moby/moby/client"
)

var protectedHostMountRoots = []string{
	"/",
	"/proc",
	"/sys",
	"/dev",
	"/run",
	"/var/run",
	"/etc",
	"/root",
	"/home",
	"/boot",
	"/bin",
	"/sbin",
	"/lib",
	"/lib64",
	"/usr",
	"/var/lib",
	"/var/spool",
	"/var/log",
	"/opt",
	"/srv",
	"/tmp",
}

func hostMountOverlaps(left, right string) bool {
	if right == "" {
		return false
	}
	if right == "/" {
		return left == "/"
	}
	return left == right || strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/")
}

func validateAppHostMount(hostPath, ownData string, extraProtected []string) error {
	cleaned := path.Clean(filepath.ToSlash(strings.TrimSpace(hostPath)))
	if cleaned == "" || !path.IsAbs(cleaned) {
		return invalidRequest("App mount host path must be an absolute path")
	}
	if ownData != "" {
		ownClean := path.Clean(filepath.ToSlash(ownData))
		if cleaned == ownClean || strings.HasPrefix(cleaned, ownClean+"/") {
			return nil
		}
	}
	for _, root := range protectedHostMountRoots {
		if hostMountOverlaps(cleaned, root) {
			return invalidRequest("App mount source overlaps installation or system directories")
		}
	}
	for _, root := range extraProtected {
		r := path.Clean(filepath.ToSlash(strings.TrimSpace(root)))
		if r != "" && path.IsAbs(r) && hostMountOverlaps(cleaned, r) {
			return invalidRequest("App mount source overlaps installation or system directories")
		}
	}
	if rawAllowed := strings.TrimSpace(os.Getenv("APP_ALLOWED_HOST_MOUNT_ROOTS")); rawAllowed != "" {
		allowed := false
		for _, entry := range strings.Split(rawAllowed, ",") {
			root := path.Clean(filepath.ToSlash(strings.TrimSpace(entry)))
			if root == "" || root == "." || root == "/" || !path.IsAbs(root) {
				continue
			}
			if cleaned == root || strings.HasPrefix(cleaned, root+"/") {
				allowed = true
				break
			}
		}
		if !allowed {
			return invalidRequest("App mount source is outside APP_ALLOWED_HOST_MOUNT_ROOTS")
		}
	}
	return nil
}

func (s *Service) ValidateConfiguration(ctx context.Context, appID string, c *DeploymentConfiguration) error {
	if c == nil {
		return nil
	}
	if s.options.Docker == nil {
		if len(c.Volumes) > 0 || c.NetworkAlias != "" {
			return invalidRequest("APP_CONTAINER_RUNTIME_UNAVAILABLE")
		}
		return nil
	}
	d := s.options.Docker
	if err := d.CheckAlias(ctx, appID, c.NetworkAlias); err != nil {
		return invalidRequest(err.Error())
	}
	if len(c.Volumes) == 0 {
		return nil
	}
	ownData := filepath.Join(d.hostRoot, appID, "data")
	protected := make([]string, 0, len(protectedHostMountRoots)+len(d.protectedRoots))
	protected = append(protected, protectedHostMountRoots...)
	protected = append(protected, d.protectedRoots...)
	for _, v := range c.Volumes {
		if err := validateAppHostMount(v.HostPath, ownData, d.protectedRoots); err != nil {
			return err
		}
	}
	payload, err := json.Marshal(map[string]any{"volumes": c.Volumes, "protected": protected, "ownData": ownData})
	if err != nil {
		return err
	}
	bindings := []mount.Mount{{Type: mount.TypeBind, Source: "/", Target: "/__tier0_host_root__", ReadOnly: true}}
	for _, v := range c.Volumes {
		for _, reserved := range []string{d.root, "/run/tier0"} {
			if v.ContainerPath == reserved || strings.HasPrefix(reserved, v.ContainerPath+"/") || strings.HasPrefix(v.ContainerPath, reserved+"/") {
				return invalidRequest("App mount overlaps platform runtime paths")
			}
		}
		if v.ContainerPath == "/__tier0_host_root__" || strings.HasPrefix(v.ContainerPath, "/__tier0_host_root__/") {
			return invalidRequest("App mount overlaps the validation directory")
		}
		bindings = append(bindings, mount.Mount{Type: mount.TypeBind, Source: v.HostPath, Target: v.ContainerPath, ReadOnly: v.ReadOnly})
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	created, err := d.client.ContainerCreate(checkCtx, dockerclient.ContainerCreateOptions{Name: "tier0-app-preflight-" + uuid.NewString(), Config: &containerapi.Config{User: d.user, Image: d.image, Entrypoint: []string{s.options.Tools.Node}, Cmd: []string{"-e", containerPreflight, string(payload)}, Labels: map[string]string{appInstallationLabel: d.installation, appIdentityLabel: appID}}, HostConfig: &containerapi.HostConfig{Mounts: bindings, NetworkMode: "none", CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"}, LogConfig: containerapi.LogConfig{Type: "none"}}})
	if err != nil {
		return invalidRequest(fmt.Sprintf("App mount validation failed: %v", err))
	}
	defer d.remove(created.ID)
	logs, err := d.client.ContainerAttach(checkCtx, created.ID, dockerclient.ContainerAttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		return err
	}
	defer logs.Close()
	var output bytes.Buffer
	done := make(chan struct{})
	go func() { defer close(done); _, _ = stdcopy.StdCopy(&output, &output, logs.Reader) }()
	if _, err = d.client.ContainerStart(checkCtx, created.ID, dockerclient.ContainerStartOptions{}); err != nil {
		logs.Close()
		<-done
		return invalidRequest("App mount validation could not start")
	}
	result := d.client.ContainerWait(checkCtx, created.ID, dockerclient.ContainerWaitOptions{Condition: containerapi.WaitConditionNotRunning})
	var code int64
	select {
	case response := <-result.Result:
		code = response.StatusCode
	case err = <-result.Error:
	case <-checkCtx.Done():
		err = checkCtx.Err()
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		logs.Close()
		<-done
	}
	logs.Close()
	if err != nil {
		return err
	}
	if code != 0 {
		return invalidRequest(strings.TrimSpace(output.String()))
	}
	return nil
}

func (s *Service) prepareCandidate(ctx context.Context, release string, b Bundle, appID string, log io.Writer) error {
	writer := newRedactingWriter(log, configurationSecrets(b.Configuration, nil))
	defer writer.Flush()
	log = writer
	tools := s.options.Tools
	if b.Runtime.Driver == "docker" {
		if s.options.Docker == nil {
			return errors.New("App container runtime is unavailable")
		}
		tools.Run = func(ctx context.Context, spec appruntime.Spec) error {
			return s.options.Docker.Run(ctx, appID, release, spec)
		}
	}
	return Prepare(ctx, tools, release, b, appID, log)
}

func dockerStartEnvironment(b Bundle, appID, backendURL, token string, environment map[string]string) map[string]string {
	env := b.Configuration.EnvironmentValues("runtime")
	for key, value := range environment {
		env[key] = value
	}
	basePath := effectiveBasePath(b, appID)
	env["HOST"] = "0.0.0.0"
	env["HOSTNAME"] = "0.0.0.0"
	env["PORT"] = "8080"
	env["NODE_ENV"] = "production"
	env["APP_ID"] = appID
	env["TIER0_APP_ID"] = appID
	env["TIER0_RUNTIME"] = "deployed"
	env["APP_BASE_PATH"] = basePath
	env["VITE_BASE_PATH"] = basePath
	env["NEXT_PUBLIC_BASE_PATH"] = basePath
	if environment["TIER0_API_HOST"] != "" {
		env["TIER0_API_HOST"] = backendURL
	}
	env["TIER0_RUNTIME_INGRESS_TOKEN"] = token
	env["NODE_OPTIONS"] = "--require=/run/tier0/ingress.cjs"
	if b.Runtime.DependencyMode == "bundled" || b.Runtime.isPrebuilt() {
		env["npm_config_offline"] = "true"
	}
	return env
}

func (s *Service) startCandidate(ctx context.Context, release string, b Bundle, appID string, environment map[string]string, log io.Writer) (*appruntime.Process, int, error) {
	if b.Runtime.Driver != "docker" {
		writer := newRedactingWriter(log, configurationSecrets(b.Configuration, environment))
		return StartCandidate(ctx, s.options.Tools, release, b, appID, environment, writer)
	}
	d := s.options.Docker
	if d == nil {
		return nil, 0, errors.New("App container runtime is unavailable")
	}
	mac := hmac.New(sha256.New, []byte(s.options.ConfigurationKey))
	_, _ = mac.Write([]byte("tier0/app-ingress/v1/" + appID + "/" + filepath.Base(release)))
	token := hex.EncodeToString(mac.Sum(nil))
	env := dockerStartEnvironment(b, appID, d.backendURL, token, environment)
	log = newRedactingWriter(log, configurationSecrets(b.Configuration, env))
	arguments := []string{b.Runtime.Entry}
	if b.Runtime.Entry == "" {
		var err error
		arguments, err = s.options.Tools.scriptArguments(b.Runtime.PackageManager, b.Runtime.StartScript)
		if err != nil {
			return nil, 0, err
		}
	}
	bindings := []MountBinding{}
	for _, v := range b.Configuration.Volumes {
		bindings = append(bindings, MountBinding{HostPath: v.HostPath, ContainerPath: v.ContainerPath, ReadOnly: v.ReadOnly})
	}
	// The persistent release is the only platform-owned tree exposed to this App.
	spec := appruntime.Spec{Node: s.options.Tools.Node, Directory: filepath.Join(release, filepath.FromSlash(b.Runtime.SourceDir)), Arguments: arguments, Environment: env, Log: log}
	p, address, err := d.launch(ctx, appID, release, spec, bindings, b.Configuration.NetworkAlias, true, b.Runtime.Image)
	if err != nil {
		return nil, 0, err
	}
	if err = p.WaitHealthyWithHeaders(ctx, address, b.Runtime.HealthPath, http.Header{"X-Tier0-Runtime-Token": []string{token}}); err != nil {
		_ = p.Stop()
		return nil, 0, err
	}
	return p, 8080, nil
}

// Upstream resolves only resources owned by the running installation.
func (s *Service) Upstream(id string) (*url.URL, http.Header, error) {
	_, err := s.Resolve(id)
	if err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	state := s.states[id]
	s.mu.Unlock()
	if state == nil {
		return nil, nil, errors.New("App is not running")
	}
	route := state.route.Load()
	if route == nil {
		return nil, nil, errors.New("App is not running")
	}
	address := fmt.Sprintf("127.0.0.1:%d", route.port)
	headers := http.Header{}
	if s.options.Docker != nil {
		if containerAddress := s.options.Docker.Address(route.process); containerAddress != "" {
			address = containerAddress
		}
		if token := s.options.Docker.Token(route.process); token != "" {
			headers.Set("X-Tier0-Runtime-Token", token)
		}
	}
	return &url.URL{Scheme: "http", Host: address}, headers, nil
}

func (s *Service) activateCandidate(ctx context.Context, process, previous *appruntime.Process) (func() error, error) {
	if s.options.Docker != nil {
		return s.options.Docker.Activate(ctx, process, previous)
	}
	return func() error { return nil }, nil
}

func (s *Service) redactConfigurationLogs(id, release, text string) string {
	reference, err := os.ReadFile(filepath.Join(s.options.Root, id, "logs", release+".configuration"))
	if os.IsNotExist(err) {
		return text
	}
	if err != nil {
		return "App configuration logs unavailable"
	}
	configuration, err := s.configurationForRef(string(reference), id)
	if err != nil {
		return "App configuration logs unavailable"
	}
	for _, variable := range configuration.Environment {
		if variable.Secret && variable.Value != nil && *variable.Value != "" {
			text = strings.ReplaceAll(text, *variable.Value, "[redacted]")
		}
	}
	return text
}

func configurationSecrets(c *DeploymentConfiguration, platform map[string]string) []string {
	values := []string{}
	if c != nil {
		for _, v := range c.Environment {
			if v.Secret && v.Value != nil && *v.Value != "" {
				values = append(values, *v.Value)
			}
		}
	}
	for key, value := range platform {
		if value != "" && (strings.Contains(key, "TOKEN") || strings.Contains(key, "KEY") || strings.Contains(key, "SECRET") || strings.Contains(key, "PASSWORD")) {
			values = append(values, value)
		}
	}
	return values
}
