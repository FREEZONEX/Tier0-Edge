package appinstall

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"backend/internal/appruntime"
	"github.com/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/moby/moby/api/pkg/stdcopy"
	containerapi "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	networkapi "github.com/moby/moby/api/types/network"
	dockerclient "github.com/moby/moby/client"
)

//go:embed container_ingress.cjs
var containerIngress string

//go:embed container_preflight.cjs
var containerPreflight string

const appInstallationLabel = "com.tier0.app.installation"
const appIdentityLabel = "com.tier0.app.id"

type MountBinding struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
}

// DockerRuntime uses the daemon and immutable image that own this Backend.
// App containers receive an explicit environment and only their release mounts.
type DockerRuntime struct {
	client                                                         *dockerclient.Client
	root, hostRoot, image, network, installation, backendURL, user string
	owner                                                          string
	protectedRoots                                                 []string
	mu                                                             sync.Mutex
	handles                                                        map[*appruntime.Process]*appContainer
	aliasMu                                                        sync.Mutex
}

type appContainer struct {
	id, appID, alias, address, token string
}

func NewDockerRuntime(ctx context.Context, root string, backendPort int) (*DockerRuntime, error) {
	if _, err := os.Stat("/.dockerenv"); err != nil {
		return nil, nil
	}
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		return nil, nil
	}
	client, err := dockerclient.New(dockerclient.WithHost("unix:///var/run/docker.sock"))
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = client.Close()
		}
	}()
	info, err := client.Info(ctx, dockerclient.InfoOptions{})
	if err != nil {
		return nil, fmt.Errorf("App Docker daemon unavailable: %w", err)
	}
	for _, option := range info.Info.SecurityOptions {
		if strings.Contains(option, "rootless") {
			return nil, errors.New("App containers require the installation rootful Docker daemon")
		}
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	inspected, err := client.ContainerInspect(ctx, hostname, dockerclient.ContainerInspectOptions{})
	if err != nil {
		return nil, fmt.Errorf("identify Backend container: %w", err)
	}
	self := inspected.Container
	d := &DockerRuntime{client: client, root: filepath.Clean(root), image: self.Image, user: self.Config.User, owner: self.ID, handles: map[*appruntime.Process]*appContainer{}}
	longest := 0
	for _, binding := range self.Mounts {
		if binding.Type == mount.TypeBind {
			d.protectedRoots = append(d.protectedRoots, filepath.Clean(binding.Source))
		}
		rel, err := filepath.Rel(binding.Destination, root)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && len(binding.Destination) > longest {
			if binding.Type != mount.TypeBind {
				continue
			}
			d.hostRoot = filepath.Join(binding.Source, rel)
			longest = len(binding.Destination)
		}
	}
	if d.hostRoot == "" {
		return nil, errors.New("App root must be on the installation persistent bind mount")
	}
	if self.NetworkSettings == nil {
		return nil, errors.New("Backend Docker network unavailable")
	}
	d.network = strings.TrimSpace(os.Getenv("RUNTIME_NETWORK_NAME"))
	if d.network == "" && len(self.NetworkSettings.Networks) == 1 {
		for name := range self.NetworkSettings.Networks {
			d.network = name
		}
	}
	endpoint := self.NetworkSettings.Networks[d.network]
	if endpoint == nil || !endpoint.IPAddress.IsValid() || d.network == "host" || d.network == "bridge" {
		return nil, errors.New("App containers require the Backend installation user-defined network")
	}
	d.backendURL = "http://" + net.JoinHostPort(endpoint.IPAddress.String(), fmt.Sprint(backendPort))
	digest := sha256.Sum256([]byte(d.hostRoot + "\x00" + d.network))
	d.installation = hex.EncodeToString(digest[:16])
	if err := d.cleanupAbandonedBuilds(ctx); err != nil {
		return nil, err
	}
	ok = true
	return d, nil
}

func (d *DockerRuntime) hostPath(name string) (string, error) {
	rel, err := filepath.Rel(d.root, name)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("App release escapes the installation root")
	}
	return filepath.Join(d.hostRoot, rel), nil
}

func (d *DockerRuntime) CheckAlias(ctx context.Context, appID, alias string) error {
	if alias == "" {
		return nil
	}
	listed, err := d.client.ContainerList(ctx, dockerclient.ContainerListOptions{All: true, Filters: make(dockerclient.Filters).Add("network", d.network)})
	if err != nil {
		return err
	}
	for _, item := range listed.Items {
		found, err := d.client.ContainerInspect(ctx, item.ID, dockerclient.ContainerInspectOptions{})
		if err != nil {
			return err
		}
		if found.Container.NetworkSettings == nil {
			continue
		}
		endpoint := found.Container.NetworkSettings.Networks[d.network]
		if endpoint != nil && (slices.Contains(endpoint.Aliases, alias) || slices.Contains(endpoint.DNSNames, alias)) && (item.Labels[appIdentityLabel] != appID || item.Labels[appInstallationLabel] != d.installation) {
			return errors.New("App network alias is already in use")
		}
	}
	return nil
}

func (d *DockerRuntime) remove(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	inspected, err := d.client.ContainerInspect(ctx, id, dockerclient.ContainerInspectOptions{})
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if inspected.Container.Config == nil || inspected.Container.Config.Labels[appInstallationLabel] != d.installation {
		return errors.New("App container installation ownership mismatch")
	}
	_, err = d.client.ContainerRemove(ctx, id, dockerclient.ContainerRemoveOptions{Force: true})
	if errdefs.IsNotFound(err) {
		return nil
	}
	return err
}

func (d *DockerRuntime) launch(ctx context.Context, appID, release string, spec appruntime.Spec, bindings []MountBinding, alias string, serving bool, images ...string) (*appruntime.Process, string, error) {
	image := d.image
	if len(images) > 0 && images[0] != "" {
		image = images[0]
	}
	if serving {
		if err := d.removeStale(ctx, appID); err != nil {
			return nil, "", err
		}
	}
	hostRelease, err := d.hostPath(release)
	if err != nil {
		return nil, "", err
	}
	if err = d.CheckAlias(ctx, appID, alias); err != nil {
		return nil, "", err
	}
	mounts := []mount.Mount{{Type: mount.TypeBind, Source: hostRelease, Target: release}}
	if serving {
		guardDirectory := filepath.Join(d.root, appID, "platform")
		if err := os.MkdirAll(guardDirectory, 0700); err != nil {
			return nil, "", err
		}
		guard := filepath.Join(guardDirectory, "ingress.cjs")
		if err := os.WriteFile(guard, []byte(containerIngress), 0600); err != nil {
			return nil, "", err
		}
		hostGuard, err := d.hostPath(guard)
		if err != nil {
			return nil, "", err
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: hostGuard, Target: "/run/tier0/ingress.cjs", ReadOnly: true})
	}
	if cache := spec.Environment["npm_config_cache"]; cache != "" {
		if err := os.MkdirAll(cache, 0700); err != nil {
			return nil, "", err
		}
		hostCache, err := d.hostPath(cache)
		if err != nil {
			return nil, "", err
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: hostCache, Target: cache})
	}
	ownData := filepath.Join(d.hostRoot, appID, "data")
	for _, binding := range bindings {
		if err := validateAppHostMount(binding.HostPath, ownData, d.protectedRoots); err != nil {
			return nil, "", err
		}
		if binding.ContainerPath == "/" || binding.ContainerPath == release || strings.HasPrefix(release, binding.ContainerPath+"/") || strings.HasPrefix(binding.ContainerPath, release+"/") {
			return nil, "", errors.New("App mount overlaps its executable release")
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: binding.HostPath, Target: binding.ContainerPath, ReadOnly: binding.ReadOnly})
	}
	environment := make([]string, 0, len(spec.Environment)+1)
	for key, value := range spec.Environment {
		environment = append(environment, key+"="+value)
	}
	phase := "build"
	if serving {
		phase = "runtime"
	}
	labels := map[string]string{appInstallationLabel: d.installation, appIdentityLabel: appID, "com.tier0.app.release": filepath.Base(release), "com.tier0.app.kind": phase, "com.tier0.app.backend": d.owner}
	created, err := d.client.ContainerCreate(ctx, dockerclient.ContainerCreateOptions{
		Name:             "tier0-app-" + strings.ReplaceAll(appID, "-", "")[:12] + "-" + uuid.NewString()[:8],
		Config:           &containerapi.Config{User: d.user, Image: image, Entrypoint: []string{spec.Node}, Cmd: spec.Arguments, WorkingDir: spec.Directory, Env: environment, Labels: labels},
		HostConfig:       &containerapi.HostConfig{Mounts: mounts, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"}, LogConfig: containerapi.LogConfig{Type: "none"}},
		NetworkingConfig: &networkapi.NetworkingConfig{EndpointsConfig: map[string]*networkapi.EndpointSettings{d.network: {}}},
	})
	if err != nil {
		return nil, "", fmt.Errorf("create App container: %w", err)
	}
	waitCtx, cancel := context.WithCancel(context.Background())
	logs, err := d.client.ContainerAttach(waitCtx, created.ID, dockerclient.ContainerAttachOptions{Stream: true, Stdout: true, Stderr: true})
	if err != nil {
		cancel()
		_ = d.remove(created.ID)
		return nil, "", err
	}
	if _, err = d.client.ContainerStart(ctx, created.ID, dockerclient.ContainerStartOptions{}); err != nil {
		logs.Close()
		cancel()
		_ = d.remove(created.ID)
		return nil, "", fmt.Errorf("start App container: %w", err)
	}
	inspected, err := d.client.ContainerInspect(ctx, created.ID, dockerclient.ContainerInspectOptions{})
	if err != nil {
		logs.Close()
		cancel()
		_ = d.remove(created.ID)
		return nil, "", err
	}
	address := ""
	if inspected.Container.NetworkSettings != nil {
		endpoint := inspected.Container.NetworkSettings.Networks[d.network]
		if endpoint != nil && endpoint.IPAddress.IsValid() {
			address = net.JoinHostPort(endpoint.IPAddress.String(), "8080")
		}
	}
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		output := spec.Log
		if output == nil {
			output = io.Discard
		}
		_, _ = stdcopy.StdCopy(output, output, logs.Reader)
	}()
	registered := make(chan struct{})
	process := appruntime.Manage(func() error { err := d.remove(created.ID); cancel(); logs.Close(); return err }, func() error {
		<-registered
		defer cancel()
		defer d.remove(created.ID)
		defer func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			for process, item := range d.handles {
				if item.id == created.ID {
					delete(d.handles, process)
				}
			}
		}()
		result := d.client.ContainerWait(waitCtx, created.ID, dockerclient.ContainerWaitOptions{Condition: containerapi.WaitConditionNotRunning})
		var outcome error
		select {
		case response := <-result.Result:
			if response.StatusCode != 0 {
				outcome = fmt.Errorf("App container exited with status %d", response.StatusCode)
			}
		case err := <-result.Error:
			outcome = err
		case <-waitCtx.Done():
			outcome = waitCtx.Err()
		}
		select {
		case <-logDone:
		case <-time.After(time.Second):
			logs.Close()
			<-logDone
		}
		logs.Close()
		if flusher, ok := spec.Log.(interface{ Flush() error }); ok {
			if err := flusher.Flush(); outcome == nil {
				outcome = err
			}
		}
		return outcome
	})
	if serving {
		d.mu.Lock()
		d.handles[process] = &appContainer{id: created.ID, appID: appID, alias: alias, address: address, token: spec.Environment["TIER0_RUNTIME_INGRESS_TOKEN"]}
		d.mu.Unlock()
	}
	close(registered)
	if serving && address == "" {
		_ = process.Stop()
		return nil, "", errors.New("App container exited before receiving a healthy network endpoint")
	}
	return process, address, nil
}

func (d *DockerRuntime) Run(ctx context.Context, appID, release string, spec appruntime.Spec) error {
	p, _, err := d.launch(ctx, appID, release, spec, nil, "", false)
	if err != nil {
		return err
	}
	defer p.Stop()
	return p.Wait(ctx)
}

func (d *DockerRuntime) Address(process *appruntime.Process) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if item := d.handles[process]; item != nil {
		return item.address
	}
	return ""
}

// Activate adds the candidate alias only after health succeeds. The previous
// container keeps its network until the committed route replaces it. A failed
// activation is cleaned up by the caller stopping the uncommitted candidate.
func (d *DockerRuntime) Activate(ctx context.Context, process, _ *appruntime.Process) (func() error, error) {
	d.aliasMu.Lock()
	defer d.aliasMu.Unlock()
	d.mu.Lock()
	candidate := d.handles[process]
	d.mu.Unlock()
	if candidate == nil || candidate.alias == "" {
		return func() error { return nil }, nil
	}
	if err := d.CheckAlias(ctx, candidate.appID, candidate.alias); err != nil {
		return nil, err
	}
	if _, err := d.client.NetworkDisconnect(ctx, d.network, dockerclient.NetworkDisconnectOptions{Container: candidate.id, Force: true}); err != nil {
		return nil, err
	}
	if _, err := d.client.NetworkConnect(ctx, d.network, dockerclient.NetworkConnectOptions{Container: candidate.id, EndpointConfig: &networkapi.EndpointSettings{Aliases: []string{candidate.alias}}}); err != nil {
		return nil, err
	}
	inspected, err := d.client.ContainerInspect(ctx, candidate.id, dockerclient.ContainerInspectOptions{})
	if err != nil {
		return nil, err
	}
	if inspected.Container.NetworkSettings == nil {
		return nil, errors.New("App candidate network endpoint is unavailable")
	}
	endpoint := inspected.Container.NetworkSettings.Networks[d.network]
	if endpoint == nil || !endpoint.IPAddress.IsValid() {
		return nil, errors.New("App candidate network endpoint is unavailable")
	}
	d.mu.Lock()
	candidate.address = net.JoinHostPort(endpoint.IPAddress.String(), "8080")
	d.mu.Unlock()
	return func() error { return nil }, nil
}

func (d *DockerRuntime) removeStale(ctx context.Context, appID string) error {
	current, err := d.client.ContainerList(ctx, dockerclient.ContainerListOptions{All: true, Filters: make(dockerclient.Filters).Add("label", appInstallationLabel+"="+d.installation).Add("label", appIdentityLabel+"="+appID).Add("label", "com.tier0.app.kind=runtime")})
	if err != nil {
		return err
	}
	d.mu.Lock()
	active := map[string]bool{}
	for _, item := range d.handles {
		active[item.id] = true
	}
	d.mu.Unlock()
	for _, item := range current.Items {
		if !active[item.ID] {
			if err := d.remove(item.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *DockerRuntime) Token(process *appruntime.Process) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if item := d.handles[process]; item != nil {
		return item.token
	}
	return ""
}

// A build has no API credentials, but it must not survive its owning Backend.
// Live Backends belonging to the same installation retain their own work.
func (d *DockerRuntime) cleanupAbandonedBuilds(ctx context.Context) error {
	listed, err := d.client.ContainerList(ctx, dockerclient.ContainerListOptions{All: true, Filters: make(dockerclient.Filters).Add("label", appInstallationLabel+"="+d.installation).Add("label", "com.tier0.app.kind=build")})
	if err != nil {
		return err
	}
	for _, item := range listed.Items {
		owner := item.Labels["com.tier0.app.backend"]
		if owner == "" {
			continue
		}
		if owner != d.owner {
			parent, err := d.client.ContainerInspect(ctx, owner, dockerclient.ContainerInspectOptions{})
			if err != nil && !errdefs.IsNotFound(err) {
				return err
			}
			if err == nil && parent.Container.State != nil && parent.Container.State.Running {
				continue
			}
		}
		if err := d.remove(item.ID); err != nil {
			return err
		}
	}
	return nil
}
