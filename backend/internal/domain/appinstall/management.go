package appinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	domainlicense "backend/internal/domain/license"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/unsv2"
	"backend/internal/repo"
	"github.com/google/uuid"
)

type InstallRequest struct {
	MCP                  *mcpConfirmation         `json:"mcp,omitempty"`
	Configuration        *DeploymentConfiguration `json:"configuration,omitempty"`
	ConfigurationRef     string                   `json:"configurationRef,omitempty"`
	SkipInvalidRoles     bool                     `json:"skipInvalidRoles,omitempty"`
	RolePlanDigest       string                   `json:"rolePlanDigest,omitempty"`
	CollectionPlanDigest string                   `json:"collectionPlanDigest,omitempty"`
	packageDigest        string
	RenameRoleKeys       []string      `json:"renameRoleKeys,omitempty"`
	FileID               string        `json:"fileId"`
	AppID                string        `json:"appId,omitempty"`
	IdempotencyKey       string        `json:"idempotencyKey"`
	Collections          []unsv2.Grant `json:"collections,omitempty"`
	AllowReplace         bool          `json:"allowReplace,omitempty"`
	PackageIdentity      string        `json:"packageIdentity,omitempty"`
}
type Management struct {
	runtime              *Service
	credentials          *Credentials
	uns                  *unsv2.Service
	sources              *sourcestream.Service
	assets               *asset.Service
	initialStorageTarget func(centerID, collectionID string) (string, error)
	root                 string
	ctx                  context.Context
	cancel               context.CancelFunc
	mu                   sync.Mutex
	metadataMu           sync.Mutex
	closed               bool
	jobs                 sync.WaitGroup
	installLocks         map[string]*sync.Mutex
	installSlots         chan struct{}
}

func NewManagement(ctx context.Context, runtime *Service, credentials *Credentials, uns *unsv2.Service, assets *asset.Service, root string, sources ...*sourcestream.Service) (*Management, error) {
	if runtime == nil || credentials == nil || uns == nil || assets == nil {
		return nil, errors.New("native App management unavailable")
	}
	if err := recoverCollectionOwners(ctx); err != nil {
		return nil, err
	}
	if err := reconcileCloudCollectionTTL(ctx); err != nil {
		return nil, err
	}
	if err := repo.NewAsyncJobRepo(ctx).RecoverNativeAppJobs(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	m := &Management{runtime: runtime, credentials: credentials, uns: uns, assets: assets, root: root, ctx: ctx, cancel: cancel, installLocks: map[string]*sync.Mutex{}, installSlots: make(chan struct{}, 2)}
	if len(sources) > 0 {
		m.sources = sources[0]
	}
	if err := m.recoverActivations(ctx); err != nil {
		cancel()
		return nil, err
	}
	m.runtime.options.ActivateConfiguration = m.activateConfiguration
	return m, nil
}

// SetSourceRuntime is called during bootstrap, before management HTTP routes
// are served. NativeApps itself must exist earlier when the gateway is wired.
func (m *Management) SetSourceRuntime(sources *sourcestream.Service) {
	m.sources = sources
}

// BindInitialStorageTarget connects the Fleet deterministic target-collection
// resolver so first-time Cloud App imports on member nodes can atomically queue
// collection definitions before their initial snapshot records in the same FIFO.
func (m *Management) BindInitialStorageTarget(target func(centerID, collectionID string) (string, error)) {
	m.initialStorageTarget = target
}

func (m *Management) snapshot(ctx context.Context, fileID string) (string, error) {
	id, err := strconv.ParseInt(fileID, 10, 64)
	if err != nil || id <= 0 {
		return "", invalidRequest("invalid App file ID")
	}
	subject, ok := contextx.SubjectFrom(ctx)
	run := mcpRunFrom(ctx)
	if !ok || subject.AuthType != "session" && (run == nil || run.fileID != fileID || run.api.management != m) {
		return "", forbiddenRequest("App upload requires a platform session")
	}
	item, reader, _, err := m.assets.Open(ctx, id)
	if err != nil {
		return "", err
	}
	defer reader.Close()
	if item.CreatedBy != subject.UserID {
		return "", forbiddenRequest("App ZIP must be uploaded by the current user")
	}
	if item.SizeBytes > MaxBundleBytes {
		return "", invalidRequest("App ZIP exceeds size limit")
	}
	dir := filepath.Join(m.root, "uploads")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, "app-*.zip")
	if err != nil {
		return "", err
	}
	ok = false
	defer func() {
		if !ok {
			os.Remove(file.Name())
		}
	}()
	var target io.Writer = file
	var hasher hash.Hash
	if run != nil {
		hasher = sha256.New()
		target = io.MultiWriter(file, hasher)
	}
	n, err := io.Copy(target, io.LimitReader(contextReader{ctx: ctx, reader: reader}, MaxBundleBytes+1))
	closeErr := file.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if n > MaxBundleBytes {
		return "", errors.New("App ZIP exceeds size limit")
	}
	if run != nil && hex.EncodeToString(hasher.Sum(nil)) != run.SHA256 {
		return "", invalidRequest("App ZIP does not match the confirmed SHA-256")
	}
	ok = true
	return file.Name(), nil
}
func (m *Management) Preview(ctx context.Context, fileID string) (Bundle, error) {
	name, err := m.snapshot(ctx, fileID)
	if err != nil {
		return Bundle{}, err
	}
	defer os.Remove(name)
	run := mcpRunFrom(ctx)
	bundle, err := inspectBundle(name, run != nil)
	if err != nil {
		return Bundle{}, invalidRequest(err.Error())
	}
	if run != nil {
		if bundle.Kiosk != nil {
			return Bundle{}, ErrMCPKioskReview
		}
		if bundle.InvalidRoles {
			return Bundle{}, invalidRequest("Invalid roles.json. Only role definitions are allowed.")
		}
		if bundle.Metadata != nil || bundle.CloudCollections != nil || len(bundle.Ignored) != 0 || len(bundle.Configuration.Environment) != 0 {
			return Bundle{}, invalidRequest("Use the App page to review resource imports or environment configuration")
		}
		if len(bundle.Roles) > 0 {
			if err := run.requireRoles(ctx); err != nil {
				return Bundle{}, err
			}
		}
	}
	if err := ValidateRuntimeTarget(bundle.Runtime.Target, m.runtime.runtimeEnvironment()); err != nil {
		return Bundle{}, invalidRequest(err.Error())
	}
	bundle.RolePlan, err = previewRolePlan(ctx, bundle.Roles)
	if err != nil {
		return Bundle{}, err
	}
	digest, err := packageDigest(ctx, name)
	if err != nil {
		return Bundle{}, err
	}
	existing, err := m.matchingInstall(ctx, bundle, digest)
	if err != nil {
		return Bundle{}, err
	}
	if existing != nil {
		if row, e := repo.NewUnsMetaRepo(ctx).Get(ctx, existing.AppID, true, "app"); e == nil && (row.DeletedAt != 0 || row.NativeAppTrashRevision != 0) {
			return Bundle{}, invalidRequest(recycleBinAppMessage)
		} else if e != nil && !errors.Is(e, repo.ErrNotFound) {
			return Bundle{}, e
		}
		bundle.ExistingApp = &ExistingApp{AppID: existing.AppID, Name: existing.Name, Version: existing.Version, SamePackage: existing.PackageSHA256 == digest}
		if existing.PackageSHA256 != digest {
			old, err := m.installedBundle(*existing)
			if err != nil {
				return Bundle{}, err
			}
			if old.CloudCollections != nil && bundle.Metadata != nil {
				return Bundle{}, invalidRequest("Cloud Collection to metadata.json format switch is unsupported; keep the Cloud Collection format or import as a separate App")
			}
			if err := validateCloudSnapshotReplacement(old.CloudCollections, bundle.CloudCollections); err != nil {
				return Bundle{}, err
			}
			bundle.CloudCollections = mergeCloudRetired(old.CloudCollections, bundle.CloudCollections)
			if bundle.CloudCollections != nil {
				bundle.CloudCollections.AppName = bundle.Name
			}
		}
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("nativeApp/package/"+packageIdentity(bundle))).String()
	if existing != nil {
		id = existing.AppID
	}
	if bundle.CloudCollections != nil {
		err = metadataTransaction(ctx, func(ctx context.Context) error {
			var previewErr error
			bundle.MetadataPlan, previewErr = m.previewCloudCollections(ctx, id, bundle.CloudCollections)
			if previewErr == nil && existing != nil {
				bundle.CollectionPlanDigest, previewErr = cloudCollectionPlanDigest(ctx, id, digest, bundle.CloudCollections)
			}
			return previewErr
		})
	} else {
		bundle.MetadataPlan, err = m.previewMetadata(ctx, id, bundle.Metadata)
	}
	if err != nil {
		return Bundle{}, err
	}
	configuration := defaultConfiguration(bundle)
	if existing == nil {
		m.runtime.initialAccess(uuid.NewSHA1(uuid.NameSpaceOID, []byte("nativeApp/package/"+packageIdentity(bundle))).String(), configuration)
	}
	if existing != nil {
		old, err := m.installedBundle(*existing)
		if err != nil {
			return Bundle{}, err
		}
		if err = m.runtime.loadConfiguration(&old, existing.AppID); err != nil {
			return Bundle{}, err
		}
		configuration = old.Configuration
		definition, err := repo.NewUnsMetaRepo(ctx).Get(ctx, existing.AppID, false, "app")
		if err != nil {
			return Bundle{}, err
		}
		var header commonAppHeader
		if json.Unmarshal(definition.Data, &header) != nil {
			return Bundle{}, errors.New("App definition invalid")
		}
		configuration.Name, configuration.Description = header.Name, header.Description
		mergeDeclaredEnvironment(configuration, defaultConfiguration(bundle))
	}
	bundle.PreviewConfiguration = maskedConfiguration(configuration)
	bundle.Capabilities = m.runtime.configurationCapabilities()
	return bundle, nil
}
func (m *Management) Install(ctx context.Context, request InstallRequest) (map[string]any, error) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.AuthType != "session" || !contextx.HasResource(subject, "uns.app.manage") || request.MCP != nil {
		return nil, forbiddenRequest("native App management permission required")
	}
	return m.enqueueInstall(ctx, subject, request)
}

func (m *Management) enqueueInstall(ctx context.Context, subject contextx.Subject, request InstallRequest) (map[string]any, error) {
	if strings.TrimSpace(request.IdempotencyKey) != request.IdempotencyKey || len(request.IdempotencyKey) < 1 || len(request.IdempotencyKey) > 128 {
		return nil, invalidRequest("valid App idempotency key required")
	}
	request.AllowReplace = request.AppID != ""
	// Fail early for explicit targets. A package without an App ID may
	// resolve to an installed App, so check it after resolving the package.
	jobKey := repo.NativeAppJobKey(subject.UserID, request.IdempotencyKey)
	if request.AppID != "" || strings.TrimSpace(request.FileID) == "" {
		if err := m.checkInstallJobQuota(ctx, jobKey, request.AppID); err != nil {
			return nil, err
		}
	}
	if err := m.resolveInstall(ctx, &request); err != nil {
		return nil, err
	}
	if request.AppID == "" {
		request.AppID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("nativeApp/package/"+request.PackageIdentity)).String()
	}
	if _, err := uuid.Parse(request.AppID); err != nil {
		return nil, invalidRequest("invalid App identity")
	}
	configurationLock := m.appLock("configuration/" + request.AppID)
	configurationLock.Lock()
	defer configurationLock.Unlock()
	if row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, request.AppID, true, "app"); err == nil && (row.DeletedAt != 0 || row.NativeAppTrashRevision != 0) {
		return nil, invalidRequest(recycleBinAppMessage)
	} else if err != nil && !errors.Is(err, repo.ErrNotFound) {
		return nil, err
	}
	err := m.prepareInstallConfiguration(ctx, &request)
	if err != nil {
		return nil, err
	}
	// Persist only an immutable encrypted configuration reference in the job.
	// Creating the job before App/Collection definition changes makes replay deterministic.
	// Serialize quota checks and job creation under quotaLock so concurrent
	// requests cannot race past max_apps while installations are still pending.
	quotaLock := m.appLock("configuration/quota")
	quotaLock.Lock()
	defer quotaLock.Unlock()
	if err := m.checkInstallJobQuota(ctx, jobKey, request.AppID); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("native App management stopped")
	}
	job, created, err := repo.NewAsyncJobRepo(ctx).CreateNativeAppJob(ctx, request, subject.UserID, request.IdempotencyKey)
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if created {
		m.jobs.Add(1)
	}
	m.mu.Unlock()
	if created {
		run := mcpRunFrom(ctx)
		go func() {
			defer m.jobs.Done()
			jobCtx := contextx.WithSubject(m.ctx, subject)
			if run != nil {
				run.releaseID = mcpReleaseID(job)
				jobCtx = context.WithValue(jobCtx, mcpRunKey{}, run)
			}
			jobs := repo.NewAsyncJobRepo(jobCtx)
			select {
			case m.installSlots <- struct{}{}:
				defer func() { <-m.installSlots }()
			case <-jobCtx.Done():
				return
			}
			if err := jobs.MarkAsyncJobRunning(jobCtx, job.JobKey); err != nil {
				return
			}
			result, err := m.install(jobCtx, request)
			if err != nil {
				failureCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = jobs.MarkAsyncJobFailed(failureCtx, job.JobKey, err.Error(), map[string]any{"appId": request.AppID})
				return
			}
			_ = jobs.MarkAsyncJobSucceeded(jobCtx, job.JobKey, result)
		}()
	}
	return map[string]any{"jobId": job.JobKey, "appId": request.AppID, "status": job.Status, "replayed": !created}, nil
}
func (m *Management) install(ctx context.Context, request InstallRequest) (repo.AppInstallation, error) {
	packageLock := m.appLock("package/" + request.PackageIdentity)
	packageLock.Lock()
	defer packageLock.Unlock()
	lock := m.appLock(request.AppID)
	lock.Lock()
	defer lock.Unlock()
	return m.installLocked(ctx, request)
}
func (m *Management) isInstalledApp(ctx context.Context, appID string) (bool, error) {
	if strings.TrimSpace(appID) == "" {
		return false, nil
	}
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
	if errors.Is(err, repo.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return row.ReleaseID != "" && row.Stage != "uninstalled", nil
}
func (m *Management) checkAppQuota(ctx context.Context) error {
	count, err := repo.NewAppInstallationRepo(ctx).CountInstalled(ctx)
	if err != nil {
		return fmt.Errorf("failed to count installed Apps: %w", err)
	}
	return domainlicense.Default().CheckQuota("max_apps", count)
}

func (m *Management) checkInstallJobQuota(ctx context.Context, jobKey, appID string) error {
	// CreateNativeAppJob validates the user and normalized request on replay.
	// Replaying even a failed job does not start another installation.
	if _, err := repo.NewAsyncJobRepo(ctx).GetAsyncJob(ctx, jobKey); !errors.Is(err, repo.ErrNotFound) {
		return err
	}
	installed, err := m.isInstalledApp(ctx, appID)
	if err != nil || installed {
		return err
	}
	return m.checkAppQuotaForNewInstall(ctx, appID)
}

func (m *Management) checkAppQuotaForNewInstall(ctx context.Context, targetAppID string) error {
	nativeApps, err := repo.NewAsyncJobRepo(ctx).CountReservedNativeApps(ctx, targetAppID)
	if err != nil {
		return fmt.Errorf("failed to count native App installations: %w", err)
	}
	return domainlicense.Default().CheckQuota("max_apps", nativeApps)
}

func (m *Management) appLock(id string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	lock := m.installLocks[id]
	if lock == nil {
		lock = &sync.Mutex{}
		m.installLocks[id] = lock
	}
	return lock
}
func (m *Management) installLocked(ctx context.Context, request InstallRequest) (repo.AppInstallation, error) {
	if run := mcpRunFrom(ctx); run != nil {
		if err := run.checkInstall(ctx, request); err != nil {
			return repo.AppInstallation{}, err
		}
	}
	quotaLock := m.appLock("configuration/quota")
	quotaLock.Lock()
	installed, qerr := m.isInstalledApp(ctx, request.AppID)
	if qerr == nil && !installed {
		qerr = m.checkAppQuota(ctx)
	}
	quotaLock.Unlock()
	if qerr != nil {
		return repo.AppInstallation{}, qerr
	}
	path, err := m.snapshot(ctx, request.FileID)
	if err != nil {
		return repo.AppInstallation{}, err
	}
	defer os.Remove(path)
	bundle, err := inspectBundle(path, request.MCP != nil)
	if err != nil {
		return repo.AppInstallation{}, err
	}
	if request.MCP != nil && bundle.Kiosk != nil {
		return repo.AppInstallation{}, ErrMCPKioskReview
	}
	if err := ValidateRuntimeTarget(bundle.Runtime.Target, m.runtime.runtimeEnvironment()); err != nil {
		return repo.AppInstallation{}, invalidRequest(err.Error())
	}
	if request.ConfigurationRef != "" {
		configuration, err := m.runtime.configurationForRef(request.ConfigurationRef, request.AppID)
		if err != nil {
			return repo.AppInstallation{}, err
		}
		bundle.Configuration = configuration
		bundle.ConfigurationRef = request.ConfigurationRef
	}
	if request.MCP != nil && (bundle.InvalidRoles || (len(bundle.Roles) != 0) != (request.RolePlanDigest != "")) {
		return repo.AppInstallation{}, invalidRequest("Invalid or unconfirmed App role definitions")
	}
	if bundle.InvalidRoles && !request.SkipInvalidRoles {
		return repo.AppInstallation{}, invalidRequest("Confirm the roles.json warning before importing")
	}
	digest, err := packageDigest(ctx, path)
	if err != nil {
		return repo.AppInstallation{}, err
	}
	request.packageDigest = digest
	if packageIdentity(bundle) != request.PackageIdentity {
		return repo.AppInstallation{}, invalidRequest("App package identity changed after submission")
	}
	target, targetErr := repo.NewAppInstallationRepo(ctx).Get(ctx, request.AppID)
	if targetErr != nil && !errors.Is(targetErr, repo.ErrNotFound) {
		return repo.AppInstallation{}, targetErr
	}
	if appRow, appErr := repo.NewUnsMetaRepo(ctx).Get(ctx, request.AppID, true, "app"); appErr == nil && (appRow.DeletedAt != 0 || appRow.NativeAppTrashRevision != 0) {
		return repo.AppInstallation{}, invalidRequest(recycleBinAppMessage)
	} else if appErr != nil && !errors.Is(appErr, repo.ErrNotFound) {
		return repo.AppInstallation{}, appErr
	}
	if targetErr == nil && target.ReleaseID != "" {
		old, err := m.installedBundle(target)
		if err != nil {
			return repo.AppInstallation{}, err
		}
		if packageIdentity(old) != request.PackageIdentity {
			return repo.AppInstallation{}, invalidRequest("replacement package belongs to a different App")
		}
		if target.PackageSHA256 != digest {
			if old.CloudCollections != nil && bundle.Metadata != nil {
				return repo.AppInstallation{}, invalidRequest("Cloud Collection to metadata.json format switch is unsupported; keep the Cloud Collection format or import as a separate App")
			}
			if err := validateCloudSnapshotReplacement(old.CloudCollections, bundle.CloudCollections); err != nil {
				return repo.AppInstallation{}, err
			}
			bundle.CloudCollections = mergeCloudRetired(old.CloudCollections, bundle.CloudCollections)
			if bundle.CloudCollections != nil {
				bundle.CloudCollections.AppName = bundle.Name
			}
		}
	}
	existing, err := m.matchingInstall(ctx, bundle, digest)
	if err != nil {
		return repo.AppInstallation{}, err
	}
	if existing != nil {
		if existing.AppID != request.AppID {
			return repo.AppInstallation{}, invalidRequest("this App is already installed; use the existing installation")
		}
		old, err := m.installedBundle(*existing)
		if err != nil {
			return repo.AppInstallation{}, err
		}
		if existing.PackageSHA256 == digest && existing.Stage == "ready" && old.ConfigurationRef == request.ConfigurationRef {
			if len(request.Collections) > 0 {
				return repo.AppInstallation{}, invalidRequest("existing App grants cannot be changed by a repeated install")
			}
			if len(bundle.Roles) > 0 || bundle.CloudCollections != nil {
				if err := m.provisionDefinition(ctx, request, bundle); err != nil {
					return repo.AppInstallation{}, err
				}
			}
			if err := waitCloudCollectionIndexes(ctx, request.AppID, bundle.CloudCollections); err != nil {
				return repo.AppInstallation{}, err
			}
			if err := m.activateCloudCollectionTTL(ctx, request.AppID, bundle.CloudCollections); err != nil {
				return repo.AppInstallation{}, fmt.Errorf("activate Cloud Collection TTL: %w", err)
			}
			return *existing, nil
		}
		if !request.AllowReplace && existing.PackageSHA256 != digest {
			return repo.AppInstallation{}, invalidRequest("this App is already installed; confirm replacement to update it")
		}
	}
	var runtimeConfiguration *DeploymentConfiguration
	if request.ConfigurationRef != "" {
		runtimeConfiguration = bundle.Configuration
	}
	rollbackOnFailure := targetErr == nil && target.ReleaseID != ""
	var metadataSnapshot *installMetadataSnapshot
	result, err := m.runtime.install(ctx, request.AppID, path, func(ctx context.Context, id string) error {
		if run := mcpRunFrom(ctx); run != nil {
			if err := run.checkInstall(ctx, request); err != nil {
				return err
			}
		}
		m.metadataMu.Lock()
		snapshot, err := m.provisionInstallDefinition(ctx, request, bundle)
		m.metadataMu.Unlock()
		if err != nil {
			return err
		}
		metadataSnapshot = snapshot
		if err := waitCloudCollectionIndexes(ctx, id, bundle.CloudCollections); err != nil {
			return err
		}
		if err := m.setDefinitionEnabled(ctx, id, true); err != nil {
			return err
		}
		return m.credentials.Ensure(ctx, id)
	}, bundle.CloudCollections, runtimeConfiguration)
	if err != nil {
		if rollbackOnFailure && metadataSnapshot != nil {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			rollbackErr := m.rollbackInstallMetadata(rollbackCtx, metadataSnapshot)
			cancel()
			if rollbackErr != nil {
				return result, errors.Join(err, fmt.Errorf("restore App metadata after failed installation: %w", rollbackErr))
			}
		}
		return result, err
	}
	if err := m.activateCloudCollectionTTL(ctx, request.AppID, bundle.CloudCollections); err != nil {
		return result, fmt.Errorf("activate Cloud Collection TTL: %w", err)
	}
	return result, nil
}
func (m *Management) Job(ctx context.Context, id string) (map[string]any, error) {
	subject, _ := contextx.SubjectFrom(ctx)
	job, err := repo.NewAsyncJobRepo(ctx).GetAsyncJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job.JobType != repo.NativeAppInstallJob || job.CreatedBy != subject.UserID {
		return nil, repo.ErrNotFound
	}
	var request InstallRequest
	_ = json.Unmarshal(job.RequestJSON, &request)
	return installJobStatus(ctx, job, request.AppID), nil
}

func installJobStatus(ctx context.Context, job repo.AsyncJob, appID string) map[string]any {
	stage := "preparing"
	switch job.Status {
	case repo.AsyncJobStatusPending:
		stage = "queued"
	case repo.AsyncJobStatusSucceeded:
		stage = "ready"
	case repo.AsyncJobStatusFailed:
		stage = "failed"
	default:
		if appID != "" {
			if row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID); err == nil && row.OperationID != "" {
				stage = row.Stage
			}
		}
	}
	return map[string]any{"jobId": job.JobKey, "appId": appID, "stage": stage, "status": job.Status, "progress": job.Progress, "error": job.ErrorMessage, "result": job.ResultJSON}
}
func (m *Management) Action(ctx context.Context, id, action string) error {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok || subject.AuthType != "session" || !contextx.HasResource(subject, "uns.app.manage") {
		return forbiddenRequest("native App management permission required")
	}
	return m.action(ctx, id, action)
}

func (m *Management) action(ctx context.Context, id, action string) error {
	if _, err := uuid.Parse(id); err != nil {
		return invalidRequest("invalid App identity")
	}
	lock := m.appLock(id)
	lock.Lock()
	defer lock.Unlock()
	if run := mcpRunFrom(ctx); run != nil {
		if err := run.refresh(ctx); err != nil {
			return err
		}
		row, err := run.managedApp(ctx, id)
		if err != nil {
			return err
		}
		if action != "stop" {
			bundle, err := m.installedBundle(row)
			if err != nil {
				return err
			}
			if err := m.runtime.loadConfiguration(&bundle, id); err != nil {
				return err
			}
			if err := validateMCPConfiguration(bundle.Configuration); err != nil {
				return err
			}
			if run.installOwner == "" {
				if _, _, err := run.runtimeDefinition(ctx, id); err != nil {
					return err
				}
			}
			if _, _, err := m.credentials.validate(ctx, id); err != nil {
				return err
			}
		}
	}
	if _, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app"); err != nil {
		return err
	}
	switch action {
	case "refreshCredentials":
		return m.credentials.Refresh(ctx, id)
	case "start":
		return m.runtime.StartWithPrepare(ctx, id, m.credentials.HealNativeWriteScope)
	case "uninstall":
		if err := m.runtime.Stop(ctx, id); err != nil {
			return err
		}
		if err := m.credentials.Revoke(ctx, id); err != nil {
			return err
		}
		if err := m.setDefinitionEnabled(ctx, id, false); err != nil {
			return err
		}
		return m.runtime.Uninstall(ctx, id)
	case "stop":
		return m.runtime.Stop(ctx, id)
	case "restart":
		if err := m.runtime.Stop(ctx, id); err != nil {
			return err
		}
		return m.runtime.StartWithPrepare(ctx, id, m.credentials.HealNativeWriteScope)
	default:
		return invalidRequest("unsupported native App action")
	}
}

func (m *Management) setDefinitionEnabled(ctx context.Context, id string, enabled bool) error {
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
	if err != nil {
		return err
	}
	if row.MountID != nil {
		return forbiddenRequest("mounted Apps cannot be changed by local installation")
	}
	var data unsv2.AppData
	if err = json.Unmarshal(row.Data, &data); err != nil {
		return err
	}
	status := "disabled"
	if enabled {
		status = "active"
	}
	if data.Status == status {
		return nil
	}
	data.Status = status
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	_, err = m.uns.Apply(ctx, unsv2.Batch{Mode: "sync", IdempotencyKey: "native-state-" + id + "-" + strconv.FormatInt(row.Revision, 10), Items: []unsv2.Change{{OpID: "app", Action: "meta.replace", Kind: "app", ID: unsv2.Identity{ID: id}, ExpectedRevision: row.Revision, Data: raw}}})
	return err
}
func (m *Management) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.cancel()
	m.mu.Unlock()
	m.jobs.Wait()
}
