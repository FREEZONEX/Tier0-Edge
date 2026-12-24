package appinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/appgateway"
	"backend/internal/appruntime"
	"backend/internal/infra/privatefs"
	"backend/internal/repo"
	"github.com/google/uuid"
	"github.com/zeromicro/go-zero/core/logx"
)

type Options struct {
	AccessGateway         *appgateway.Gateway
	Root                  string
	ConfigurationKey      string
	ActivateConfiguration func(context.Context, string, *DeploymentConfiguration) (func() error, func() error, error)
	Tools                 Tools
	Repository            *repo.AppInstallationRepo
	// Validate checks that the App is a local, live UNS v2 App. HTTP permission
	// checks remain mandatory at the authenticated management boundary.
	Validate    func(context.Context, string) error
	Environment func(context.Context, string) (map[string]string, error)
}
type appRoute struct {
	process        *appruntime.Process
	port           int
	releaseID      string
	healthPath     string
	staticPrefixes []string
	publicFiles    []string
	artifactMode   string
	accessMode     string
}

type appState struct {
	route          atomic.Pointer[appRoute]
	mu             sync.Mutex
	process        *appruntime.Process
	port           int
	staticPrefixes []string
	publicFiles    []string
	log            *appLogWriter
	generation     uint64
	restarts       []time.Time
}
type Service struct {
	options    Options
	ctx        context.Context
	cancel     context.CancelFunc
	mu         sync.Mutex
	states     map[string]*appState
	closed     bool
	operations sync.WaitGroup
}

func (s *Service) runtimeEnvironment() RuntimeEnvironment {
	return detectRuntimeEnvironment(s.options.Tools.Node)
}

func New(ctx context.Context, options Options) (*Service, error) {
	if !filepath.IsAbs(options.Root) || options.Repository == nil || options.Validate == nil {
		return nil, errors.New("native App installation configuration unavailable")
	}
	if err := os.MkdirAll(options.Root, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(options.Root)
	if err != nil || !info.IsDir() || !privatefs.IsPrivate(options.Root, info) {
		return nil, errors.New("native App directory must be private to this installation")
	}
	ctx, cancel := context.WithCancel(ctx)
	return &Service{options: options, ctx: ctx, cancel: cancel, states: map[string]*appState{}}, nil
}
func (s *Service) enter(id string) (*appState, func(), error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, nil, errors.New("invalid native App identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, nil, errors.New("native App service stopped")
	}
	state := s.states[id]
	if state == nil {
		state = &appState{}
		s.states[id] = state
	}
	s.operations.Add(1)
	return state, s.operations.Done, nil
}
func (s *Service) operationContext(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}
func (s *Service) releasePath(id, release string) (string, error) {
	if _, err := uuid.Parse(id); err != nil {
		return "", errors.New("invalid App identity")
	}
	if _, err := uuid.Parse(release); err != nil {
		return "", errors.New("invalid App release identity")
	}
	return filepath.Join(s.options.Root, id, "releases", release), nil
}
func (s *Service) cleanupReleaseLogs(id string, keep ...string) {
	if _, err := uuid.Parse(id); err != nil {
		return
	}
	if err := cleanupAppLogs(filepath.Join(s.options.Root, id, "logs"), keep...); err != nil {
		logx.Errorf("App %s old log cleanup failed: %v", id, err)
	}
}

func (s *Service) relocateDir(id, release string) (string, error) {
	if _, err := uuid.Parse(id); err != nil {
		return "", errors.New("invalid App identity")
	}
	if _, err := uuid.Parse(release); err != nil {
		return "", errors.New("invalid App release identity")
	}
	return filepath.Join(s.options.Root, id, "relocate", release), nil
}
func (s *Service) environment(ctx context.Context, id string) (map[string]string, error) {
	if s.options.Environment == nil {
		return map[string]string{}, nil
	}
	return s.options.Environment(ctx, id)
}
func (s *Service) Install(ctx context.Context, id, filename string) (repo.AppInstallation, error) {
	return s.install(ctx, id, filename, nil, nil)
}

// applyPreparedCloudCollections makes the committed installation manifest
// match the effective declarations (including retired lineage) used during
// provisioning, instead of the raw ZIP's shorter list.
func applyPreparedCloudCollections(bundle *Bundle, prepared *CloudCollections) {
	if bundle != nil && prepared != nil {
		bundle.CloudCollections = prepared
	}
}

func (s *Service) install(ctx context.Context, id, filename string, prepareCredentials func(context.Context, string) error, preparedCloudCollections *CloudCollections, configurations ...*DeploymentConfiguration) (result repo.AppInstallation, resultErr error) {
	state, leave, err := s.enter(id)
	if err != nil {
		return result, err
	}
	defer leave()
	state.mu.Lock()
	defer state.mu.Unlock()
	ctx, cancel := s.operationContext(ctx)
	defer cancel()
	if prepareCredentials == nil {
		if err = s.options.Validate(ctx, id); err != nil {
			return result, err
		}
	}
	operation := uuid.NewString()
	previous, err := s.options.Repository.Begin(ctx, id, operation)
	if err != nil {
		return result, err
	}
	defer func() {
		if resultErr != nil {
			failureCtx, c := context.WithTimeout(context.Background(), 5*time.Second)
			defer c()
			_ = s.options.Repository.Fail(failureCtx, id, operation, resultErr.Error())
		}
	}()
	file, err := os.Open(filename)
	if err != nil {
		return result, err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, contextReader{ctx: ctx, reader: file})
	file.Close()
	if err != nil {
		return result, err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	release := uuid.NewString()
	if run := mcpRunFrom(ctx); run != nil {
		release = run.releaseID
	}
	candidate, err := s.releasePath(id, release)
	if err != nil {
		return result, err
	}
	relocateDir, err := s.relocateDir(id, release)
	if err != nil {
		return result, err
	}
	if err = os.MkdirAll(filepath.Dir(candidate), 0700); err != nil {
		return result, err
	}
	if err = s.options.Repository.Candidate(ctx, id, operation, release); err != nil {
		return result, err
	}
	committed := false
	candidateCreated := false
	defer func() {
		if !committed {
			if candidateCreated {
				_ = os.RemoveAll(candidate)
			}
			_ = os.RemoveAll(relocateDir)
		}
	}()
	bundle, err := ExtractBundle(ctx, filename, candidate)
	if err != nil {
		return result, err
	}
	candidateCreated = true
	applyPreparedCloudCollections(&bundle, preparedCloudCollections)
	if run := mcpRunFrom(ctx); run != nil {
		// An administrative update must not transfer ownership to the updating grant.
		bundle.MCPOwner = run.installOwner
	}
	if len(configurations) > 0 && configurations[0] != nil {
		bundle.Configuration = configurations[0]
		bundle.ConfigurationRef, err = s.saveConfiguration(id, configurations[0])
		if err != nil {
			return result, err
		}
	}
	if err = s.loadConfiguration(&bundle, id); err != nil {
		return result, err
	}
	access, err := s.prepareAccess(ctx, id, bundle.Configuration)
	if err != nil {
		return result, err
	}
	if access != nil {
		defer access.Abort()
	}
	if bundle.ConfigurationRef != "" {
		bundle.ConfigurationRef, err = s.saveConfiguration(id, bundle.Configuration)
		if err != nil {
			return result, err
		}
	}
	if err = ValidateRuntimeTarget(bundle.Runtime.Target, s.runtimeEnvironment()); err != nil {
		return result, err
	}
	if previous.ReleaseID != "" {
		var old Bundle
		if json.Unmarshal(previous.Manifest, &old) != nil {
			return result, errors.New("saved App manifest is invalid")
		}
		if old.SourceAppID != "" && bundle.SourceAppID != "" && old.SourceAppID != bundle.SourceAppID {
			return result, errors.New("replacement package belongs to a different source App")
		}
		// Direct installs have no prepared manifest to carry retired declarations.
		if preparedCloudCollections == nil && bundle.CloudCollections != nil {
			bundle.CloudCollections = mergeCloudRetired(old.CloudCollections, bundle.CloudCollections)
		}
	}
	// Each release owns its log. It remains available after failed builds and
	// never gets mixed into another App or another installation's logs.
	logs := filepath.Join(s.options.Root, id, "logs")
	if err = os.MkdirAll(logs, 0700); err != nil {
		return result, err
	}
	log, err := newAppLogWriter(filepath.Join(logs, release+".log"))
	if err != nil {
		return result, err
	}
	keepLog := false
	defer func() {
		if !keepLog {
			log.Close()
		}
	}()
	s.cleanupReleaseLogs(id, release, previous.ReleaseID)
	if err = s.options.Repository.Stage(ctx, id, operation, "building"); err != nil {
		return result, err
	}
	if bundle.ConfigurationRef != "" {
		if err = os.WriteFile(filepath.Join(logs, release+".configuration"), []byte(bundle.ConfigurationRef), 0600); err != nil {
			return result, err
		}
	}
	if err = s.prepareCandidate(ctx, candidate, bundle, id, log); err != nil {
		return result, fmt.Errorf("App dependency/build phase failed: %w", err)
	}
	// Build without credentials. Only a successful candidate may initialize
	// resources and obtain its workload identity before starting the server.
	if prepareCredentials != nil {
		if err = prepareCredentials(ctx, id); err != nil {
			return result, err
		}
	}
	if err = s.options.Validate(ctx, id); err != nil {
		return result, err
	}
	if err = s.options.Repository.Stage(ctx, id, operation, "starting"); err != nil {
		return result, err
	}
	environment, err := s.environment(ctx, id)
	if err != nil {
		return result, err
	}
	publicFiles, err := resolvePublicFiles(candidate, bundle)
	if err != nil {
		return result, err
	}
	staticPrefixes, err := resolveStaticPrefixes(candidate, bundle)
	if err != nil {
		return result, err
	}
	healthCtx, healthCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer healthCancel()
	process, port, err := s.startCandidate(healthCtx, candidate, bundle, id, environment, log)
	if err != nil {
		return result, err
	}
	publish := false
	defer func() {
		if !publish {
			_ = process.Stop()
		}
	}()
	completeConfiguration := func() error { return nil }
	if s.options.ActivateConfiguration != nil {
		var undo func() error
		undo, completeConfiguration, err = s.options.ActivateConfiguration(ctx, id, bundle.Configuration)
		if err != nil {
			return result, err
		}
		defer func() {
			if !committed {
				if rollbackErr := undo(); rollbackErr != nil {
					resultErr = errors.Join(resultErr, rollbackErr)
				}
			}
		}()
	}
	manifest, err := json.Marshal(bundle)
	if err != nil {
		return result, err
	}
	if run := mcpRunFrom(ctx); run != nil {
		if err := run.refresh(ctx); err != nil {
			return result, err
		}
	}
	if err = s.options.Repository.Commit(ctx, id, operation, previous.Revision, release, manifest, digest, bundle.Configuration.Name, bundle.Version, nativeAccessRoutes(access)); err != nil {
		return result, err
	}
	committed = true
	oldProcess, oldLog := state.process, state.log
	state.process = process
	state.port = port
	state.staticPrefixes = append([]string(nil), staticPrefixes...)
	state.publicFiles = append([]string(nil), publicFiles...)
	state.log = log
	state.route.Store(&appRoute{
		process:        state.process,
		port:           state.port,
		releaseID:      release,
		healthPath:     bundle.Runtime.HealthPath,
		staticPrefixes: state.staticPrefixes,
		publicFiles:    state.publicFiles,
		artifactMode:   bundle.Runtime.ArtifactMode,
		accessMode:     bundleAccessMode(bundle),
	})
	state.generation++
	state.restarts = nil
	keepLog = true
	publish = true
	if access != nil {
		access.Publish()
	}
	if cleanupErr := completeConfiguration(); cleanupErr != nil {
		// The journal is retained for the next recovery; the committed App is live.
		logx.Errorf("App %s activation journal cleanup failed: %v", id, cleanupErr)
	}
	if oldProcess != nil {
		_ = oldProcess.Stop()
	}
	if oldLog != nil {
		_ = oldLog.Close()
	}
	s.cleanupReleaseLogs(id, release)
	if previous.ReleaseID != "" && previous.ReleaseID != release {
		if oldRelocate, err := s.relocateDir(id, previous.ReleaseID); err == nil {
			_ = os.RemoveAll(oldRelocate)
		}
	}
	go s.observe(id, state, process)
	result = previous
	result.ReleaseID = release
	result.AttemptReleaseID = release
	result.Manifest = manifest
	result.PackageSHA256 = digest
	result.Name = bundle.Configuration.Name
	result.Version = bundle.Version
	result.Revision = previous.Revision + 1
	result.Status = "running"
	result.DesiredState = "running"
	result.Stage = "ready"
	result.OperationID = ""
	result.LastError = ""
	result.UpdatedAt = time.Now().UnixMilli()
	return result, nil
}
func (s *Service) observe(id string, state *appState, process *appruntime.Process) {
	select {
	case <-s.ctx.Done():
		return
	case <-process.Done():
	}
	_, leave, err := s.enter(id)
	if err != nil {
		return
	}
	defer leave()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.process != process || s.ctx.Err() != nil {
		return
	}
	state.process = nil
	state.port = 0
	state.route.Store(nil)
	if state.log != nil {
		state.log.Close()
		state.log = nil
	}
	generation := state.generation
	for s.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
		row, err := s.options.Repository.Get(ctx, id)
		cancel()
		if err != nil || row.DesiredState != "running" || row.ReleaseID == "" {
			return
		}
		now := time.Now()
		kept := state.restarts[:0]
		for _, at := range state.restarts {
			if now.Sub(at) < 5*time.Minute {
				kept = append(kept, at)
			}
		}
		state.restarts = kept
		ctx, cancel = context.WithTimeout(s.ctx, 5*time.Second)
		if len(state.restarts) >= 3 {
			_ = s.options.Repository.SetState(ctx, id, "", "failed", "App exited repeatedly; automatic restart limit reached (3 in 5 minutes). Start manually after checking logs")
			cancel()
			return
		}
		delay := time.Second << uint(len(state.restarts))
		state.restarts = append(state.restarts, now)
		_ = s.options.Repository.SetState(ctx, id, "", "starting", fmt.Sprintf("App process exited; restarting in %s (%d/3)", delay, len(state.restarts)))
		cancel()
		state.mu.Unlock()
		timer := time.NewTimer(delay)
		select {
		case <-s.ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
		state.mu.Lock()
		// Stop, uninstall, replacement or a manual start supersedes this retry.
		if s.ctx.Err() != nil || state.generation != generation || state.process != nil {
			return
		}
		ctx, cancel = s.operationContext(s.ctx)
		err = s.options.Validate(ctx, id)
		if err == nil {
			err = s.startLocked(ctx, state, row)
		}
		cancel()
		if err == nil {
			return
		}
	}
}
func (s *Service) Start(ctx context.Context, id string) error {
	return s.StartWithPrepare(ctx, id, nil)
}

// StartWithPrepare runs an optional pre-start hook (such as credential
// self-healing) under the same per-app runtime lock as Start and automatic
// restarts, strictly after confirming no process is already running and
// immediately before loading environment variables for the new process.
func (s *Service) StartWithPrepare(ctx context.Context, id string, prepare func(context.Context, string) error) error {
	state, leave, err := s.enter(id)
	if err != nil {
		return err
	}
	defer leave()
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.process != nil {
		return nil
	}
	state.generation++
	state.restarts = nil
	ctx, cancel := s.operationContext(ctx)
	defer cancel()
	if err = s.options.Validate(ctx, id); err != nil {
		return err
	}
	row, err := s.options.Repository.Get(ctx, id)
	if err != nil {
		return err
	}
	if prepare != nil {
		if err = prepare(ctx, id); err != nil {
			return err
		}
	}
	return s.startLocked(ctx, state, row)
}
func (s *Service) startLocked(ctx context.Context, state *appState, row repo.AppInstallation) (err error) {
	var bundle Bundle
	if json.Unmarshal(row.Manifest, &bundle) != nil {
		return errors.New("invalid saved App manifest")
	}
	if err = s.loadConfiguration(&bundle, row.AppID); err != nil {
		return err
	}
	access, err := s.prepareAccess(ctx, row.AppID, bundle.Configuration)
	if err != nil {
		return err
	}
	if access != nil {
		defer access.Abort()
	}
	path, err := s.releasePath(row.AppID, row.ReleaseID)
	if err != nil {
		return err
	}
	if _, err = resolveSafeSourceRoot(path, bundle.Runtime.SourceDir); err != nil {
		return err
	}
	if bundle.Runtime.isPrebuilt() {
		relocateDir, err := s.relocateDir(row.AppID, row.ReleaseID)
		if err != nil {
			return err
		}
		if err = relocatePrebuiltBasePath(ctx, path, relocateDir, bundle, row.AppID); err != nil {
			return err
		}
	}
	publicFiles, err := resolvePublicFiles(path, bundle)
	if err != nil {
		return err
	}
	staticPrefixes, err := resolveStaticPrefixes(path, bundle)
	if err != nil {
		return err
	}
	env, err := s.environment(ctx, row.AppID)
	if err != nil {
		return err
	}
	log, err := newAppLogWriter(filepath.Join(s.options.Root, row.AppID, "logs", row.ReleaseID+".log"))
	if err != nil {
		return err
	}
	s.cleanupReleaseLogs(row.AppID, row.ReleaseID, row.AttemptReleaseID)
	if err = s.options.Repository.SetState(ctx, row.AppID, "running", "starting", ""); err != nil {
		log.Close()
		return err
	}
	healthCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	p, port, err := s.startCandidate(healthCtx, path, bundle, row.AppID, env, log)
	if err != nil {
		log.Close()
		_ = s.options.Repository.SetState(ctx, row.AppID, "running", "failed", err.Error())
		return err
	}
	if err = s.options.Repository.SetState(ctx, row.AppID, "running", "running", ""); err != nil {
		p.Stop()
		log.Close()
		return err
	}
	state.process = p
	state.port = port
	state.staticPrefixes = append([]string(nil), staticPrefixes...)
	state.publicFiles = append([]string(nil), publicFiles...)
	state.log = log
	state.route.Store(&appRoute{
		process:        state.process,
		port:           state.port,
		releaseID:      row.ReleaseID,
		healthPath:     bundle.Runtime.HealthPath,
		staticPrefixes: state.staticPrefixes,
		publicFiles:    state.publicFiles,
		artifactMode:   bundle.Runtime.ArtifactMode,
		accessMode:     bundleAccessMode(bundle),
	})
	if access != nil {
		access.Publish()
	}
	state.generation++
	go s.observe(row.AppID, state, p)
	return nil
}
func (s *Service) Stop(ctx context.Context, id string) error {
	state, leave, err := s.enter(id)
	if err != nil {
		return err
	}
	defer leave()
	state.mu.Lock()
	defer state.mu.Unlock()
	state.generation++
	if err = s.options.Repository.SetState(ctx, id, "stopped", "stopped", ""); err != nil {
		return err
	}
	state.route.Store(nil)
	if state.process != nil {
		err = state.process.Stop()
		state.process = nil
		state.port = 0
	}
	if state.log != nil {
		state.log.Close()
		state.log = nil
	}
	return err
}

// Uninstall removes only recorded executable releases. Collections, uploads,
// logs and the App's persistent directory are retained.
func (s *Service) Uninstall(ctx context.Context, id string) error {
	if err := s.Stop(ctx, id); err != nil {
		return err
	}
	state, leave, err := s.enter(id)
	if err != nil {
		return err
	}
	defer leave()
	state.mu.Lock()
	defer state.mu.Unlock()
	state.generation++
	if err = s.options.Repository.Uninstall(ctx, id); err != nil {
		return err
	}
	if s.options.AccessGateway != nil {
		access, err := s.options.AccessGateway.PrepareNative(ctx, id, "path", 0, nil)
		if err != nil {
			return err
		}
		access.Publish()
	}
	return errors.Join(
		os.RemoveAll(filepath.Join(s.options.Root, id, "releases")),
		os.RemoveAll(filepath.Join(s.options.Root, id, "relocate")),
	)
}

// Resolve returns only live, process-owned loopback endpoints. Stored status or
// arbitrary manifest URLs are never accepted as proxy destinations.
func (s *Service) Resolve(id string) (int, error) {
	route, err := s.resolveRoute(id)
	if err != nil {
		return 0, err
	}
	return route.port, nil
}

func (s *Service) resolveRoute(id string) (*appRoute, error) {
	checkCtx, cancel := context.WithTimeout(s.ctx, 3*time.Second)
	defer cancel()
	if err := s.options.Validate(checkCtx, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	state := s.states[id]
	s.mu.Unlock()
	if state == nil {
		return nil, errors.New("App is not running")
	}
	route := state.route.Load()
	if route == nil {
		return nil, errors.New("App is not running")
	}
	select {
	case <-route.process.Done():
		return nil, errors.New("App is not running")
	default:
		return route, nil
	}
}

// StaticPrefixes describes URL paths the installed service serves at its root.
// The gateway calls this only after authenticating and resolving a live App.
func (s *Service) StaticPrefixes(id string) []string {
	s.mu.Lock()
	state := s.states[id]
	s.mu.Unlock()
	if state == nil {
		return nil
	}
	route := state.route.Load()
	if route == nil {
		return nil
	}
	return append([]string(nil), route.staticPrefixes...)
}

func (s *Service) PublicFiles(id string) []string {
	s.mu.Lock()
	state := s.states[id]
	s.mu.Unlock()
	if state == nil {
		return nil
	}
	route := state.route.Load()
	if route == nil {
		return nil
	}
	return append([]string(nil), route.publicFiles...)
}

// ServesAtRoot reports whether the running App is a prebuilt bundle mounted at
// "/" on a dedicated origin (subdomain or port mode) rather than "/apps/<id>".
func (s *Service) ServesAtRoot(id string) bool {
	s.mu.Lock()
	state := s.states[id]
	s.mu.Unlock()
	if state == nil {
		return false
	}
	route := state.route.Load()
	if route == nil {
		return false
	}
	return route.servesAtRoot()
}

func (route *appRoute) servesAtRoot() bool {
	return route.artifactMode == "prebuilt" && (route.accessMode == "subdomain" || route.accessMode == "port")
}

func bundleAccessMode(b Bundle) string {
	if b.Configuration == nil || b.Configuration.AccessMode == "" {
		return "path"
	}
	return b.Configuration.AccessMode
}

func (s *Service) Restore(ctx context.Context) error {
	if err := s.options.Repository.Recover(ctx); err != nil {
		return err
	}
	rows, err := s.options.Repository.List(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ReleaseID != "" || row.AttemptReleaseID != "" {
			s.cleanupReleaseLogs(row.AppID, row.ReleaseID, row.AttemptReleaseID)
		}
		if row.ReleaseID == "" {
			continue
		}
		if gateway := s.options.AccessGateway; gateway != nil {
			if err = s.reconcileGeneratedAccess(ctx, row, gateway.NativeConfig().SubdomainSuffix); err != nil {
				_ = s.options.Repository.SetState(ctx, row.AppID, "", "failed", err.Error())
				continue
			}
		}
		if row.DesiredState == "running" {
			if err = s.Start(ctx, row.AppID); err != nil {
				_ = s.options.Repository.SetState(ctx, row.AppID, "", "failed", err.Error())
			}
		} else {
			_ = s.options.Repository.SetState(ctx, row.AppID, "stopped", "stopped", "")
		}
	}
	return nil
}

// Logs is bounded and resolves a release from the installation record, never a
// caller-supplied path. Credential values are removed before a management view.
func (s *Service) Logs(ctx context.Context, id string) (string, error) {
	if _, err := uuid.Parse(id); err != nil {
		return "", errors.New("invalid App identity")
	}
	if err := s.options.Validate(ctx, id); err != nil {
		return "", err
	}
	row, err := s.options.Repository.Get(ctx, id)
	if err != nil {
		return "", err
	}
	release := row.AttemptReleaseID
	if release == "" {
		release = row.ReleaseID
	}
	text, err := s.readLogTail(id, release)
	if err != nil {
		return "", err
	}
	environment, err := s.environment(ctx, id)
	if err != nil {
		return "", err
	}
	for key, value := range environment {
		key = strings.ToUpper(key)
		if len(value) >= 8 && (strings.Contains(key, "KEY") || strings.Contains(key, "TOKEN") || strings.Contains(key, "SECRET") || strings.Contains(key, "PASSWORD")) {
			text = strings.ReplaceAll(text, value, "[redacted]")
		}
	}
	return s.redactConfigurationLogs(id, release, text), nil
}

// Both IDs must come from the authorized installation or job, never a file path.
func (s *Service) readLogTail(id, release string) (string, error) {
	if _, err := s.releasePath(id, release); err != nil {
		return "", err
	}
	file, err := os.Open(filepath.Join(s.options.Root, id, "logs", release+".log"))
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	offset := info.Size() - 65536
	if offset < 0 {
		offset = 0
	}
	data, err := io.ReadAll(io.NewSectionReader(file, offset, 65536))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *Service) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.cancel()
	states := make([]*appState, 0, len(s.states))
	for _, state := range s.states {
		states = append(states, state)
	}
	s.mu.Unlock()
	s.operations.Wait()
	for _, state := range states {
		state.mu.Lock()
		if state.process != nil {
			_ = state.process.Stop()
			state.process = nil
			state.port = 0
			state.route.Store(nil)
		}
		if state.log != nil {
			state.log.Close()
			state.log = nil
		}
		state.mu.Unlock()
	}
}

func nativeAccessRoutes(access *appgateway.NativeReservation) []repo.AppGatewayRoute {
	if access == nil {
		return nil
	}
	return access.Routes
}
