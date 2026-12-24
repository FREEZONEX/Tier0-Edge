package appinstall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"backend/internal/contextx"
	domainlicense "backend/internal/domain/license"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
	"backend/internal/repo"

	"github.com/google/uuid"
)

// ErrMCPKioskReview is safe to report without disclosing any view paths.
var ErrMCPKioskReview = invalidRequest("Use the App page to install or replace an App with kiosk views.")

// MCP is the deployment surface for delegated users. Its private context marker
// never changes the authenticated principal into a browser session.
type MCP struct {
	management *Management
	refresh    func(context.Context, contextx.Subject) (contextx.Subject, error)
}

func NewMCP(m *Management, refresh func(context.Context, contextx.Subject) (contextx.Subject, error)) *MCP {
	return &MCP{management: m, refresh: refresh}
}

// The job stores hashes, not the OAuth token or the live grant.
type mcpConfirmation struct {
	Owner        string `json:"owner"`
	SHA256       string `json:"sha256"`
	PlanDigest   string `json:"planDigest"`
	ReplaceAppID string `json:"replaceAppId,omitempty"`
}

type mcpRunKey struct{}
type mcpRun struct {
	mcpConfirmation
	admin                    bool
	installOwner             string // Original grant, empty for an App page installation.
	runtimePermissions       []string
	api                      *MCP
	fileID, appID, releaseID string
	initial                  *DeploymentConfiguration
	roles                    []BundleRole
	rolePlanDigest           string
	definitionRevision       int64
}

func mcpRunFrom(ctx context.Context) *mcpRun {
	r, _ := ctx.Value(mcpRunKey{}).(*mcpRun)
	return r
}

func (api *MCP) authorize(ctx context.Context) (*mcpRun, error) {
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || api == nil || api.management == nil || api.refresh == nil || !mcpaccess.CanDeployApp(actor) {
		return nil, forbiddenRequest("App deployment consent required")
	}
	r := &mcpRun{api: api}
	r.Owner, _ = resourceDigest([]any{"native-app-mcp/v1", actor.UserID, actor.MCPGrantID})
	r.installOwner = r.Owner
	if err := r.refresh(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *mcpRun) refresh(ctx context.Context) error {
	return r.refreshAccess(ctx, r.rolePlanDigest != "")
}

func (r *mcpRun) requireRoles(ctx context.Context) error {
	return r.refreshAccess(ctx, true)
}

func (r *mcpRun) refreshAccess(ctx context.Context, roles bool) error {
	actor, _ := contextx.SubjectFrom(ctx)
	current, err := r.api.refresh(ctx, actor)
	if err != nil || !mcpaccess.CanDeployApp(current) || actor.UserID != current.UserID || actor.MCPGrantID != current.MCPGrantID || !domainlicense.Default().CapabilityAllowed("app") {
		return forbiddenRequest("App deployment consent expired or was revoked")
	}
	if roles && (!mcpaccess.CanManageAppRoles(actor) || !mcpaccess.CanManageAppRoles(current)) {
		return forbiddenRequest("App role management consent required")
	}
	// Deployment consent and the current workspace role are independent.
	// Recheck the role when an asynchronous operation revalidates its grant.
	r.admin, err = repo.NewIAMRepo(ctx).IsAdmin(ctx, current.UserID)
	if err != nil {
		return err
	}
	if !r.canManage(r.installOwner) {
		return repo.ErrNotFound
	}
	return nil
}

func (r *mcpRun) canManage(owner string) bool {
	return r.admin || (owner != "" && owner == r.Owner)
}

// Check ownership before revealing whether an existing release has views.
// The check applies to replacement plans, including queued revalidation,
// without changing access to status, logs or lifecycle operations.
func (r *mcpRun) checkManagedBundle(b Bundle, replacing bool) error {
	if !r.canManage(b.MCPOwner) {
		return repo.ErrNotFound
	}
	if replacing && b.Kiosk != nil {
		return ErrMCPKioskReview
	}
	return nil
}

func (r *mcpRun) managedApp(ctx context.Context, id string) (repo.AppInstallation, error) {
	return r.loadManagedApp(ctx, id, false)
}

// Role changes also set ReplaceAppID. Only a deployment plan replaces code.
func (r *mcpRun) loadManagedApp(ctx context.Context, id string, replacing bool) (repo.AppInstallation, error) {
	row, err := repo.NewAppInstallationRepo(ctx).Get(ctx, id)
	if err != nil {
		return repo.AppInstallation{}, err
	}
	var bundle Bundle
	if row.ReleaseID == "" || json.Unmarshal(row.Manifest, &bundle) != nil {
		return repo.AppInstallation{}, repo.ErrNotFound
	}
	if err := r.checkManagedBundle(bundle, replacing); err != nil {
		return repo.AppInstallation{}, err
	}
	r.installOwner = bundle.MCPOwner
	return row, nil
}

// A page installation may already have the default platform capabilities.
// Custom grants still need review in the App page.
func (r *mcpRun) runtimeDefinition(ctx context.Context, id string) (repo.UnsMeta, unsv2.AppData, error) {
	var app unsv2.AppData
	row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
	if err != nil {
		return row, app, err
	}
	if row.MountID != nil || json.Unmarshal(row.Data, &app) != nil || app.Status == "disabled" ||
		!unsv2.IsNativeAppEntry(id, app) || len(app.Collections) > 0 {
		return row, app, forbiddenRequest("Use the App page to review existing grants")
	}
	for _, permission := range app.PlatformPermissions {
		if r.installOwner != "" || !slices.Contains(unsv2.CloudAppPlatformPermissions(), permission) {
			return row, app, forbiddenRequest("Use the App page to review existing grants")
		}
	}
	return row, app, nil
}

// A package name or a predictable UUID never establishes ownership. Bind the
// confirmation to the exact installed release and current business-role state.
func (r *mcpRun) plan(ctx context.Context) (string, string, error) {
	var row repo.AppInstallation
	var definition repo.UnsMeta
	var key repo.APIKeyValidation
	var app unsv2.AppData
	var err error
	visibility := "workspaceMembers"
	if r.ReplaceAppID != "" {
		row, err = r.loadManagedApp(ctx, r.appID, true)
		if err != nil {
			return "", "", err
		}
		definition, app, err = r.runtimeDefinition(ctx, r.appID)
		if err != nil {
			return "", "", err
		}
		if _, key, err = r.api.management.credentials.validate(context.WithValue(ctx, mcpRunKey{}, r), r.appID); err != nil {
			return "", "", forbiddenRequest("Use the App page to review existing credentials")
		}
		if len(app.Roles) > 0 {
			visibility = "businessRoles"
		}
	} else {
		// A manual definition, even one without an installed release, may
		// already carry grants and its own credential. Never adopt it.
		if _, err = repo.NewUnsMetaRepo(ctx).Get(ctx, r.appID, true, "app"); err == nil {
			return "", "", repo.ErrConflict
		} else if !errors.Is(err, repo.ErrNotFound) {
			return "", "", err
		}
		if installed, err := r.api.management.isInstalledApp(ctx, r.appID); err != nil {
			return "", "", err
		} else if installed {
			return "", "", repo.ErrConflict
		}
	}
	if r.PlanDigest == "" {
		r.definitionRevision = definition.Revision
	}
	if r.rolePlanDigest != "" {
		visibility = "businessRoles"
	}
	binding := []any{"native-app-mcp/plan/v1", r.Owner, r.fileID, r.SHA256,
		r.appID, r.ReplaceAppID, row.ReleaseID, row.PackageSHA256, row.Revision, definition.Revision, app.Roles, visibility}
	if r.installOwner == "" {
		r.runtimePermissions = key.ResourceKeys
		binding = append(binding, key.ID, key.ResourceKeys)
	}
	if r.rolePlanDigest != "" {
		binding = append(binding, r.rolePlanDigest)
	}
	plan, err := resourceDigest(binding)
	return plan, visibility, err
}

func (r *mcpRun) checkInstall(ctx context.Context, request InstallRequest) error {
	if request.MCP == nil || *request.MCP != r.mcpConfirmation || request.AppID != r.appID || request.FileID != r.fileID ||
		request.RolePlanDigest != r.rolePlanDigest || request.SkipInvalidRoles || len(request.RenameRoleKeys) > 0 {
		return forbiddenRequest("Invalid MCP installation binding")
	}
	if err := r.refresh(ctx); err != nil {
		return err
	}
	if r.rolePlanDigest != "" {
		plan, err := previewRolePlan(ctx, r.roles)
		if err != nil {
			return err
		}
		if plan == nil || plan.Digest != r.rolePlanDigest {
			return repo.ErrConflict
		}
	}
	digest, _, err := r.plan(ctx)
	if err != nil {
		return err
	}
	if digest != r.PlanDigest {
		return repo.ErrConflict
	}
	return nil
}

func mcpRolePlan(plan *RolePlan) map[string]any {
	items := make([]map[string]any, 0, len(plan.Items))
	for _, role := range plan.Items {
		item := map[string]any{"role_key": role.Key, "name": role.Name, "description": role.Description,
			"action": "create", "conflict": false, "revision": role.Revision}
		if role.Revision > 0 {
			item["action"] = "reuse"
			item["existingName"], item["existingDescription"] = role.ExistingName, role.ExistingDescription
			item["conflict"] = role.Name != role.ExistingName || role.Description != "" && role.Description != role.ExistingDescription
		}
		items = append(items, item)
	}
	return map[string]any{"items": items, "digest": plan.Digest}
}

func validateMCPConfiguration(c *DeploymentConfiguration) error {
	if c == nil || len(c.Environment) != 0 || len(c.Volumes) != 0 || c.NetworkAlias != "" || c.AccessMode != "path" {
		return forbiddenRequest("Use the App page to review existing configuration")
	}
	return nil
}

func (r *mcpRun) preview(ctx context.Context, fileID, sha string) (map[string]any, error) {
	id, err := strconv.ParseInt(fileID, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != fileID || len(sha) != 64 || strings.Trim(sha, "0123456789abcdef") != "" {
		return nil, invalidRequest("Invalid App upload or SHA-256")
	}
	r.fileID, r.SHA256 = fileID, sha
	bundle, err := r.api.management.Preview(context.WithValue(ctx, mcpRunKey{}, r), fileID)
	if err != nil {
		return nil, err
	}
	r.appID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("nativeApp/package/"+packageIdentity(bundle))).String()
	if bundle.ExistingApp != nil {
		r.appID = bundle.ExistingApp.AppID
		r.ReplaceAppID = r.appID
		if err := validateMCPConfiguration(bundle.PreviewConfiguration); err != nil {
			return nil, err
		}
	} else {
		r.initial = &DeploymentConfiguration{Name: bundle.Name, Description: bundle.Description, AccessMode: "path"}
	}
	if bundle.RolePlan != nil {
		r.roles, r.rolePlanDigest = bundle.Roles, bundle.RolePlan.Digest
	}
	plan, visibility, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	r.PlanDigest = plan
	result := map[string]any{"appId": r.appID, "existingAppId": r.ReplaceAppID, "planDigest": plan, "name": bundle.Name, "version": bundle.Version, "sha256": sha, "visibility": visibility}
	if len(r.runtimePermissions) > 0 {
		result["runtimePermissions"] = r.runtimePermissions
	}
	if bundle.RolePlan != nil {
		result["rolePlan"] = mcpRolePlan(bundle.RolePlan)
	}
	return result, nil
}

func (api *MCP) Preview(ctx context.Context, fileID, sha string) (map[string]any, error) {
	r, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	return r.preview(ctx, fileID, sha)
}

func (api *MCP) Install(ctx context.Context, fileID, sha, idempotencyKey, replaceAppID, planDigest string) (map[string]any, error) {
	r, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	if len(idempotencyKey) < 1 || len(idempotencyKey) > 128 || strings.TrimSpace(idempotencyKey) != idempotencyKey || len(planDigest) != 64 {
		return nil, invalidRequest("A valid idempotency key and preview confirmation are required")
	}
	actor, _ := contextx.SubjectFrom(ctx)
	key, _ := resourceDigest([]any{"native-app-mcp/job/v1", r.Owner, idempotencyKey})
	existing, err := repo.NewAsyncJobRepo(ctx).GetAsyncJob(ctx, repo.NativeAppJobKey(actor.UserID, key))
	if err == nil {
		var original InstallRequest
		expected := mcpConfirmation{Owner: r.Owner, SHA256: sha, PlanDigest: planDigest, ReplaceAppID: replaceAppID}
		if existing.JobType != repo.NativeAppInstallJob || existing.CreatedBy != actor.UserID || json.Unmarshal(existing.RequestJSON, &original) != nil || original.MCP == nil || *original.MCP != expected || original.FileID != fileID {
			return nil, repo.ErrConflict
		}
		if original.RolePlanDigest != "" {
			if err := r.requireRoles(ctx); err != nil {
				return nil, err
			}
		}
		return map[string]any{"jobId": existing.JobKey, "appId": original.AppID, "status": existing.Status, "replayed": true}, nil
	}
	if !errors.Is(err, repo.ErrNotFound) {
		return nil, err
	}
	_, err = r.preview(ctx, fileID, sha)
	if err != nil {
		return nil, err
	}
	if r.PlanDigest != planDigest || r.ReplaceAppID != replaceAppID {
		return nil, &requestError{409, "App preview changed or replacement not confirmed"}
	}
	request := InstallRequest{FileID: fileID, AppID: replaceAppID, IdempotencyKey: key, MCP: &r.mcpConfirmation, Configuration: r.initial, RolePlanDigest: r.rolePlanDigest}
	return api.management.enqueueInstall(context.WithValue(ctx, mcpRunKey{}, r), actor, request)
}

// The attempt has an immutable log even if startup fails before publication.
// Use the database job identity so retries refer to the same attempt.
func mcpReleaseID(job repo.AsyncJob) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("native-app-mcp/release/"+strconv.FormatInt(job.ID, 10)+"/"+job.JobKey)).String()
}

func (api *MCP) Job(ctx context.Context, jobID string) (map[string]any, error) {
	return api.job(ctx, jobID, false)
}

func (api *MCP) job(ctx context.Context, jobID string, withLogs bool) (map[string]any, error) {
	r, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	job, err := repo.NewAsyncJobRepo(ctx).GetAsyncJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	actor, _ := contextx.SubjectFrom(ctx)
	var request InstallRequest
	if job.CreatedBy != actor.UserID || job.JobType != repo.NativeAppInstallJob || json.Unmarshal(job.RequestJSON, &request) != nil || request.MCP == nil || request.MCP.Owner != r.Owner {
		return nil, repo.ErrNotFound
	}
	result := installJobStatus(ctx, job, request.AppID)
	delete(result, "result")
	if job.ErrorMessage == "" {
		delete(result, "error")
	}
	if withLogs {
		text, err := api.management.runtime.readLogTail(request.AppID, mcpReleaseID(job))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		result["logs"] = text
	}
	return result, nil
}

func (api *MCP) Status(ctx context.Context, appID string) (map[string]any, error) {
	r, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	row, err := r.managedApp(ctx, appID)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"appId": appID, "version": row.Version, "sha256": row.PackageSHA256,
		"status": row.Status, "stage": row.Stage, "running": false, "healthy": false}
	if row.Status != "running" {
		return result, nil
	}
	// Only probe the live process's registered loopback target. Deployment or
	// restart during the check invalidates the observation.
	runtime := api.management.runtime
	route, err := runtime.resolveRoute(appID)
	if err != nil || route.releaseID != row.ReleaseID {
		return result, nil
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	healthy := route.process.WaitHealthy(check, route.port, route.healthPath) == nil
	if current, err := runtime.resolveRoute(appID); err == nil && current == route {
		result["running"], result["healthy"], result["url"] = true, healthy, "/apps/"+appID+"/"
	}
	return result, nil
}

func (api *MCP) Action(ctx context.Context, appID, action string) (map[string]any, error) {
	r, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	switch action {
	case "start", "stop", "restart":
	default:
		return nil, invalidRequest("Only start, stop and restart are supported")
	}
	if err = api.management.action(context.WithValue(ctx, mcpRunKey{}, r), appID, action); err != nil {
		return nil, err
	}
	return api.Status(ctx, appID)
}

func (api *MCP) Logs(ctx context.Context, appID, jobID string) (map[string]any, error) {
	if (appID == "") == (jobID == "") {
		return nil, invalidRequest("Supply exactly one of jobId or appId")
	}
	if jobID != "" {
		return api.job(ctx, jobID, true)
	}
	r, err := api.authorize(ctx)
	if err != nil {
		return nil, err
	}
	row, err := r.managedApp(ctx, appID)
	if err != nil {
		return nil, err
	}
	// A later attempt may belong to a different grant or an administrator.
	text, err := api.management.runtime.readLogTail(row.AppID, row.ReleaseID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"appId": appID, "status": row.Status, "stage": row.Stage, "logs": text}, nil
}
