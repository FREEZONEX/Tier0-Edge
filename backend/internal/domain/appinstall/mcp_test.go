package appinstall

// 独立 PostgreSQL、真实 ZIP 和 Node.js 覆盖部署、越权、重复提交与排队期间撤权。
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/asset"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
	"backend/internal/testkit"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMCPAppDeployment(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required")
	}
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	store, _ := testkit.NewTestDB(t)
	actor := contextx.Subject{UserID: 1, AuthType: "mcpOAuth", MCPRestricted: true, MCPGrantID: "grant-1",
		MCPScopes:    []string{"uns.read", "uns.app.manage", mcpaccess.AppDeployScope},
		ResourceKeys: map[string]struct{}{"uns.read": {}, "uns.app.manage": {}, "uns.app.read": {}, "uns.app.credentials": {}, "asset.file.upload": {}}}
	ctx := contextx.WithSubject(t.Context(), actor)
	var revoked, rolesRevoked atomic.Bool
	refresh := func(_ context.Context, a contextx.Subject) (contextx.Subject, error) {
		if revoked.Load() {
			return contextx.Subject{}, errors.New("revoked")
		}
		if rolesRevoked.Load() {
			a.MCPScopes = actor.MCPScopes
		}
		return a, nil
	}
	uns := unsv2.New(unsmeta.New(), refresh)
	defer uns.Close()
	root := filepath.Join(t.TempDir(), "apps")
	const secret = "mcp-test-configuration-key-for-local-runtime"
	credentials, err := NewCredentials(root, secret, "http://127.0.0.1", uns)
	require.NoError(t, err)
	runtime, err := New(ctx, Options{Root: root, Tools: Tools{Node: node}, Repository: repo.NewAppInstallationRepo(store), ConfigurationKey: secret,
		Environment: credentials.Environment, Validate: func(ctx context.Context, id string) error {
			_, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
			return err
		}})
	require.NoError(t, err)
	defer runtime.Close()
	files, err := asset.New(ctx, asset.Config{FileRoot: t.TempDir()})
	require.NoError(t, err)
	m, err := NewManagement(ctx, runtime, credentials, uns, files, root)
	require.NoError(t, err)
	defer m.Close()
	api := NewMCP(m, refresh)
	upload := func(name, version string, owner int64, extras ...map[string]string) (string, string) {
		t.Helper()
		contents := map[string]string{
			"meta.json":    `{"name":"` + name + `","version":"` + version + `","runtime":{"entry":"server.mjs","healthPath":"/healthz"}}`,
			"package.json": `{"name":"` + name + `"}`,
			"server.mjs": `import http from "node:http";
if (!process.env.TIER0_API_KEY) process.exit(1)
console.log("本地服务启动\n  worker ready");
http.createServer((req,res)=>res.writeHead(req.url === "/healthz" ? 200 : 404).end("ok")).listen(Number(process.env.PORT),process.env.HOST)`,
		}
		for _, extra := range extras {
			maps.Copy(contents, extra)
		}
		path := writeBundleZip(t, contents)
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		item, err := files.UploadContent(ctx, asset.UploadContentCommand{FileName: "app.zip", ContentType: "application/zip", Size: int64(len(raw)), UserID: owner, Reader: bytes.NewReader(raw)})
		require.NoError(t, err)
		return item["filePath"].(string), item["sha256"].(string)
	}
	waitFor := func(t *testing.T, jobID, status string) {
		t.Helper()
		var last map[string]any
		var err error
		require.Eventually(t, func() bool {
			last, err = api.Job(ctx, jobID)
			return err == nil && (last["status"] == repo.AsyncJobStatusSucceeded || last["status"] == repo.AsyncJobStatusFailed)
		}, 15*time.Second, 50*time.Millisecond)
		require.NotContains(t, last, "result")
		if status == repo.AsyncJobStatusFailed {
			require.NotEmpty(t, last["error"])
		}
		if last["status"] != status {
			job, _ := repo.NewAsyncJobRepo(ctx).GetAsyncJob(ctx, jobID)
			t.Fatalf("unexpected status %s, installation error %s", last["status"], job.ErrorMessage)
		}
	}
	file, digest := upload("mcp-test", "1", 1)
	restricted, hash := upload("mcp-restricted", "1", 1, map[string]string{
		"environment.json": `{"formatVersion":1,"variables":[{"name":"CUSTOM_VARIABLE","scope":"production","secret":true}]}`,
	})
	_, err = api.Preview(ctx, restricted, hash)
	require.ErrorContains(t, err, "Use the App page")
	kiosk := map[string]string{
		"kiosk.json": `{"schemaVersion":1,"views":[{"key":"line","entryPath":"/display","readPaths":["/events"]}]}`,
	}
	t.Run("kiosk upload requires App page", func(t *testing.T) {
		fileID, sha := upload("mcp-screen", "1", actor.UserID, kiosk)
		_, err := api.Preview(ctx, fileID, sha)
		require.ErrorIs(t, err, ErrMCPKioskReview)
		_, err = api.Install(ctx, fileID, sha, "new-screen", "", strings.Repeat("a", 64))
		require.ErrorIs(t, err, ErrMCPKioskReview)

		// Model a job confirmed before the installer knew about kiosk.json.
		run, err := api.authorize(ctx)
		require.NoError(t, err)
		run.fileID, run.SHA256, run.appID = fileID, sha, uuid.NewString()
		run.PlanDigest, _, err = run.plan(ctx)
		require.NoError(t, err)
		_, err = m.install(context.WithValue(ctx, mcpRunKey{}, run), InstallRequest{
			FileID: fileID, AppID: run.appID, MCP: &run.mcpConfirmation, PackageIdentity: "package/mcp-screen",
		})
		require.ErrorIs(t, err, ErrMCPKioskReview)
		_, err = repo.NewAppInstallationRepo(ctx).Get(ctx, run.appID)
		require.ErrorIs(t, err, repo.ErrNotFound)
	})
	otherFile, otherDigest := upload("mcp-other", "1", 2)
	_, err = api.Preview(ctx, otherFile, otherDigest)
	require.Error(t, err)
	_, err = api.Preview(ctx, file, strings.Repeat("a", 64))
	require.Error(t, err)
	_, err = m.Preview(ctx, file)
	require.Error(t, err)
	_, err = m.Install(ctx, InstallRequest{FileID: file, IdempotencyKey: "plain"})
	require.Error(t, err)
	preview, err := api.Preview(ctx, file, digest)
	require.NoError(t, err)
	require.Equal(t, "workspaceMembers", preview["visibility"])
	plan := preview["planDigest"].(string)
	_, err = api.Install(ctx, file, digest, "first", "", strings.Repeat("b", 64))
	require.Error(t, err)
	// Even a caller with separately approved data writes may only lend the
	// installed workload its read ceiling through the deployment tools.
	writer := actor
	writer.MCPScopes = append(writer.MCPScopes, "uns.write")
	writer.ResourceKeys = maps.Clone(actor.ResourceKeys)
	writer.ResourceKeys["uns.write"] = struct{}{}
	submit, err := api.Install(contextx.WithSubject(ctx, writer), file, digest, "first", "", plan)
	require.NoError(t, err)
	id, jobID := submit["appId"].(string), submit["jobId"].(string)
	waitFor(t, jobID, repo.AsyncJobStatusSucceeded)
	again, err := api.Install(ctx, file, digest, "first", "", plan)
	require.NoError(t, err)
	require.Equal(t, jobID, again["jobId"])
	require.Equal(t, true, again["replayed"])
	info, err := api.Status(ctx, id)
	require.NoError(t, err)
	require.Equal(t, true, info["running"])
	require.Equal(t, true, info["healthy"])
	require.Equal(t, "1", info["version"])
	require.Equal(t, digest, info["sha256"])
	require.Equal(t, "/apps/"+id+"/", info["url"])
	cred, err := credentials.read(id)
	require.NoError(t, err)
	key, err := repo.NewAPIKeyRepo(ctx).ValidateAPIKeyDetail(ctx, cred.Key)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"uns.read"}, key.ResourceKeys)
	logs, err := api.Logs(ctx, id, "")
	require.NoError(t, err)
	require.Contains(t, logs["logs"], "本地服务启动\n  worker ready\n")
	fromJob, err := api.Logs(ctx, "", jobID)
	require.NoError(t, err)
	require.Equal(t, logs["logs"], fromJob["logs"])
	other := actor
	other.MCPGrantID = "grant-2"
	renewed := contextx.WithSubject(ctx, other)
	// The same account with deployment scopes but without the admin role
	// remains bound to the original grant, even after requesting another one.
	setRole := func(roleID int64) {
		t.Helper()
		res := store.DB().Exec("UPDATE sys_workspace_user SET role_id=? WHERE user_id=? AND deleted_time=0", roleID, actor.UserID)
		require.NoError(t, res.Error)
		require.EqualValues(t, 1, res.RowsAffected)
	}
	setRole(repo.SystemRoleOperatorID)
	_, err = api.Status(ctx, id)
	require.NoError(t, err)
	_, err = api.Logs(renewed, "", jobID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = api.Logs(renewed, id, "")
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = api.Job(renewed, jobID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = api.Action(renewed, id, "stop")
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = api.Action(ctx, id, "uninstall")
	require.Error(t, err)
	require.Error(t, m.Action(ctx, id, "stop"))
	for _, action := range []string{"stop", "start", "restart"} {
		result, err := api.Action(ctx, id, action)
		require.NoError(t, err)
		require.Equal(t, action != "stop", result["running"])
		require.Equal(t, action != "stop", result["healthy"])
	}
	second, sha := upload("mcp-test", "2", 1)
	_, err = api.Preview(renewed, second, sha)
	require.ErrorIs(t, err, repo.ErrNotFound)
	setRole(repo.SystemRoleAdminID)
	_, err = api.Status(renewed, id)
	require.NoError(t, err)
	_, err = api.Logs(renewed, "", jobID)
	require.ErrorIs(t, err, repo.ErrNotFound)
	_, err = api.Logs(renewed, id, "")
	require.NoError(t, err)
	limited := other
	limited.MCPScopes = []string{"uns.read", "uns.app.manage"}
	_, err = api.Status(contextx.WithSubject(ctx, limited), id)
	require.Error(t, err)
	update, err := api.Preview(ctx, second, sha)
	require.NoError(t, err)
	require.Equal(t, id, update["existingAppId"])
	confirmation := update["planDigest"].(string)
	_, err = api.Install(ctx, second, sha, "update", "", confirmation)
	require.Error(t, err)
	job, err := api.Install(ctx, second, sha, "update", id, confirmation)
	require.NoError(t, err)
	waitFor(t, job["jobId"].(string), repo.AsyncJobStatusSucceeded)
	_, err = api.Install(ctx, second, sha, "stale", id, confirmation)
	require.Error(t, err)
	// A failed replacement must remain inspectable without mixing the running
	// release's output into the failed job.
	bad, badDigest := upload("mcp-test", "3", 1, map[string]string{
		"server.mjs": `throw new Error("replacement failed")`,
	})
	badPlan, err := api.Preview(ctx, bad, badDigest)
	require.NoError(t, err)
	badJob, err := api.Install(ctx, bad, badDigest, "failed-update", id, badPlan["planDigest"].(string))
	require.NoError(t, err)
	badJobID := badJob["jobId"].(string)
	waitFor(t, badJobID, repo.AsyncJobStatusFailed)
	failed, err := api.Logs(ctx, "", badJobID)
	require.NoError(t, err)
	require.Contains(t, failed["logs"], "Error: replacement failed")
	current, err := api.Logs(ctx, id, "")
	require.NoError(t, err)
	require.NotContains(t, current["logs"], "replacement failed")
	require.Contains(t, current["logs"], "worker ready")
	third, sha := upload("mcp-queued", "1", 1)
	preview, err = api.Preview(ctx, third, sha)
	require.NoError(t, err)
	for i := 0; i < cap(m.installSlots); i++ {
		m.installSlots <- struct{}{}
	}
	job, err = api.Install(ctx, third, sha, "queued", "", preview["planDigest"].(string))
	revoked.Store(true)
	for i := 0; i < cap(m.installSlots); i++ {
		<-m.installSlots
	}
	require.NoError(t, err)
	m.jobs.Wait()
	_, err = api.Action(ctx, id, "stop")
	require.Error(t, err)
	revoked.Store(false)
	waitFor(t, job["jobId"].(string), repo.AsyncJobStatusFailed)
	_, err = repo.NewAppInstallationRepo(ctx).Get(ctx, job["appId"].(string))
	require.ErrorIs(t, err, repo.ErrNotFound)

	t.Run("App page installation", func(t *testing.T) {
		// A different user installed this App in the UI with the default
		// file and native data permissions, without a collection grant.
		require.NoError(t, store.DB().Exec("INSERT INTO sys_user_info(user_id,user_name,nick_name,password,status) VALUES (11,'installer','Installer','unused-test-hash',1)").Error)
		require.NoError(t, store.DB().Exec("INSERT INTO sys_workspace_user(id,workspace_id,user_id,role_id,role_code) VALUES(101,1,11,1,'admin')").Error)
		session := contextx.WithSubject(ctx, contextx.Subject{UserID: 11, AuthType: "session", ResourceKeys: writer.ResourceKeys})
		first, _ := upload("app-page", "1", 11)
		job, err := m.Install(session, InstallRequest{FileID: first, IdempotencyKey: "app-page-install", Configuration: &DeploymentConfiguration{Name: "App page", AccessMode: "path"}})
		require.NoError(t, err)
		m.jobs.Wait()
		state, err := m.Job(session, job["jobId"].(string))
		require.NoError(t, err)
		require.Equal(t, repo.AsyncJobStatusSucceeded, state["status"], "%v", state["error"])
		appID := job["appId"].(string)
		application, err := repo.NewAppInstallationRepo(ctx).Get(ctx, appID)
		require.NoError(t, err)
		var bundle Bundle
		require.NoError(t, json.Unmarshal(application.Manifest, &bundle))
		_, installedKey, keyErr := credentials.validate(session, appID)
		require.NoError(t, keyErr)
		require.EqualValues(t, 11, installedKey.OwnerID)
		require.ElementsMatch(t, []string{"uns.read", "uns.write", "asset.file.upload"}, installedKey.ResourceKeys)
		require.Empty(t, bundle.MCPOwner)
		info, err := api.Status(renewed, appID)
		require.NoError(t, err)
		require.Equal(t, true, info["healthy"])
		for _, action := range []string{"stop", "start"} {
			_, err = api.Action(renewed, appID, action)
			require.NoError(t, err)
		}
		next, hash := upload("app-page", "2", actor.UserID)
		preview, err := api.Preview(ctx, next, hash)
		require.NoError(t, err)
		require.Equal(t, appID, preview["existingAppId"])
		require.ElementsMatch(t, installedKey.ResourceKeys, preview["runtimePermissions"])
		for i := 0; i < cap(m.installSlots); i++ {
			m.installSlots <- struct{}{}
		}
		queued, err := api.Install(ctx, next, hash, "queued-admin", appID, preview["planDigest"].(string))
		setRole(repo.SystemRoleOperatorID)
		for i := 0; i < cap(m.installSlots); i++ {
			<-m.installSlots
		}
		require.NoError(t, err)
		waitFor(t, queued["jobId"].(string), repo.AsyncJobStatusFailed)
		_, err = api.Status(ctx, appID)
		require.ErrorIs(t, err, repo.ErrNotFound)
		_, err = api.Install(ctx, next, hash, "without-admin", appID, preview["planDigest"].(string))
		require.ErrorIs(t, err, repo.ErrNotFound)
		setRole(repo.SystemRoleAdminID)
		// An in-flight update cannot keep relying on an earlier admin check.
		run, err := api.authorize(ctx)
		require.NoError(t, err)
		_, err = run.managedApp(ctx, appID)
		require.NoError(t, err)
		require.False(t, run.allowsRuntimeKey([]string{"uns.read", "control.execute"}))
		setRole(repo.SystemRoleOperatorID)
		require.ErrorIs(t, run.refresh(ctx), repo.ErrNotFound)
		setRole(repo.SystemRoleAdminID)
		updated, err := api.Install(ctx, next, hash, "update-ui-app", appID, preview["planDigest"].(string))
		require.NoError(t, err)
		waitFor(t, updated["jobId"].(string), repo.AsyncJobStatusSucceeded)
		info, err = api.Status(renewed, appID)
		require.NoError(t, err)
		require.Equal(t, "2", info["version"])
		require.True(t, info["healthy"].(bool))
		_, currentKey, err := credentials.validate(session, appID)
		require.NoError(t, err)
		require.Equal(t, installedKey.ID, currentKey.ID)
		setRole(repo.SystemRoleOperatorID)
		_, err = api.Status(ctx, appID)
		require.ErrorIs(t, err, repo.ErrNotFound)
		setRole(repo.SystemRoleAdminID)

		t.Run("kiosk views added after MCP preview", func(t *testing.T) {
			plain, sha := upload("app-page", "4", actor.UserID)
			pending, err := api.authorize(ctx)
			require.NoError(t, err)
			_, err = pending.preview(ctx, plain, sha)
			require.NoError(t, err)
			require.Equal(t, appID, pending.ReplaceAppID)

			// The App page publishes a kiosk release while the MCP update waits.
			screen, screenSHA := upload("app-page", "3", 11, kiosk)
			chosen, err := m.Install(session, InstallRequest{FileID: screen, AppID: appID, IdempotencyKey: "add-screen"})
			require.NoError(t, err)
			m.jobs.Wait()
			state, err := m.Job(session, chosen["jobId"].(string))
			require.NoError(t, err)
			require.Equal(t, repo.AsyncJobStatusSucceeded, state["status"], "%v", state["error"])

			_, err = m.install(context.WithValue(ctx, mcpRunKey{}, pending), InstallRequest{
				FileID: plain, AppID: appID, MCP: &pending.mcpConfirmation, PackageIdentity: "package/app-page", AllowReplace: true,
			})
			require.ErrorIs(t, err, ErrMCPKioskReview)
			_, err = api.Preview(ctx, plain, sha)
			require.ErrorIs(t, err, ErrMCPKioskReview)
			_, err = api.Install(ctx, plain, sha, "remove-screen", appID, pending.PlanDigest)
			require.ErrorIs(t, err, ErrMCPKioskReview)
			info, err := api.Status(ctx, appID)
			require.NoError(t, err)
			require.Equal(t, screenSHA, info["sha256"])
			// Role operations also bind the App ID but never replace the package.
			manager := actor
			manager.MCPScopes = append(manager.MCPScopes, mcpaccess.AppRolesScope)
			roleCtx := contextx.WithSubject(ctx, manager)
			_, err = api.SyncBusinessRoles(roleCtx, appID, []BundleRole{{Key: "viewer", Name: "Viewer"}}, true)
			require.NoError(t, err)
			setRole(repo.SystemRoleOperatorID)
			_, err = api.Preview(ctx, plain, sha)
			setRole(repo.SystemRoleAdminID)
			require.ErrorIs(t, err, repo.ErrNotFound)
		})
	})

	// An administrator may rotate to a broader key through the UI. Deployment
	// consent must not let an agent reuse it for new code or a restart.
	admin := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
		"uns.read": {}, "uns.write": {}, "uns.app.manage": {}, "uns.app.credentials": {},
	}})
	require.NoError(t, m.Action(admin, id, "stop"))
	require.NoError(t, m.Action(admin, id, "refreshCredentials"))
	_, key, err = credentials.validate(admin, id)
	require.NoError(t, err)
	require.Contains(t, key.ResourceKeys, "uns.write")
	_, err = api.Preview(ctx, file, digest)
	require.Error(t, err)
	_, err = api.Action(ctx, id, "start")
	require.Error(t, err)

	t.Run("roles", func(t *testing.T) {
		manager := actor
		manager.MCPScopes = append(manager.MCPScopes, mcpaccess.AppRolesScope)
		roleCtx := contextx.WithSubject(ctx, manager)
		pkg := func(version, contents string) (string, string) {
			return upload("mcp-roles", version, 1, map[string]string{"roles.json": contents})
		}
		invalid, invalidHash := pkg("1", `{"roles":[{"role_key":"operator","name":"Operator","userIds":["1"]}]}`)
		_, err := api.Preview(roleCtx, invalid, invalidHash)
		require.ErrorContains(t, err, "Invalid roles.json")
		role := repo.BusinessRole{Key: "operator", Name: "Current", Description: "Shared", UserIDs: []string{"1"}}
		require.NoError(t, SaveBusinessRole(admin, role))
		first, firstHash := pkg("1", `{"roles":[
			{"role_key":"operator","name":"Proposed","description":"Not applied"},
			{"role_key":"reviewer","default_locale":"zh-CN","role_name_i18n":{"zh-CN":"审核员","en-US":"Reviewer"}}
		]}`)
		_, err = api.Preview(ctx, first, firstHash)
		require.ErrorContains(t, err, "role management consent")
		plan, err := api.Preview(roleCtx, first, firstHash)
		require.NoError(t, err)
		require.Equal(t, "businessRoles", plan["visibility"])
		items := plan["rolePlan"].(map[string]any)["items"].([]map[string]any)
		require.Len(t, items, 2)
		require.Equal(t, "operator", items[0]["role_key"])
		require.Equal(t, "reuse", items[0]["action"])
		require.Equal(t, true, items[0]["conflict"])
		require.Equal(t, role.Name, items[0]["existingName"])
		require.Equal(t, role.Description, items[0]["existingDescription"])
		require.NotContains(t, items[0], "userIds")
		require.Equal(t, "create", items[1]["action"])
		require.Equal(t, "审核员", items[1]["name"])
		oldDigest := plan["planDigest"].(string)
		_, err = api.Install(ctx, first, firstHash, "no-consent", "", oldDigest)
		require.ErrorContains(t, err, "role management consent")

		// Revision-only changes invalidate the earlier approval.
		role.Revision = 1
		require.NoError(t, SaveBusinessRole(admin, role))
		_, err = api.Install(roleCtx, first, firstHash, "stale-roles", "", oldDigest)
		require.ErrorContains(t, err, "preview changed")
		plan, err = api.Preview(roleCtx, first, firstHash)
		require.NoError(t, err)
		digest := plan["planDigest"].(string)
		require.NotEqual(t, oldDigest, digest)
		for i := 0; i < cap(m.installSlots); i++ {
			m.installSlots <- struct{}{}
		}
		queued, err := api.Install(roleCtx, first, firstHash, "roles-queued", "", digest)
		rolesRevoked.Store(true)
		for i := 0; i < cap(m.installSlots); i++ {
			<-m.installSlots
		}
		m.jobs.Wait()
		rolesRevoked.Store(false)
		require.NoError(t, err)
		waitFor(t, queued["jobId"].(string), repo.AsyncJobStatusFailed)
		_, err = repo.NewAppInstallationRepo(ctx).Get(ctx, queued["appId"].(string))
		require.ErrorIs(t, err, repo.ErrNotFound)

		submitted, err := api.Install(roleCtx, first, firstHash, "first-roles", "", digest)
		require.NoError(t, err)
		waitFor(t, submitted["jobId"].(string), repo.AsyncJobStatusSucceeded)
		_, err = api.Install(ctx, first, firstHash, "first-roles", "", digest)
		require.ErrorContains(t, err, "role management consent")
		id := submitted["appId"].(string)
		var stored repo.BusinessRole
		require.NoError(t, store.UnsDB().Where("role_key=?", role.Key).Take(&stored).Error)
		require.Equal(t, int64(2), stored.Revision)
		require.Equal(t, role.Name, stored.Name)
		require.Equal(t, role.Description, stored.Description)
		require.Equal(t, role.UserIDs, stored.UserIDs)
		effective, err := unsv2.ResolveNativeAppRoles(ctx, id, 1)
		require.NoError(t, err)
		require.Equal(t, []unsv2.Role{{ID: "operator", Name: "Current"}}, effective)

		// Adding roles is explicit. A template's empty array needs only
		// deployment consent and cannot turn a restricted app into a public one.
		for _, update := range []struct {
			ctx            context.Context
			version, roles string
		}{
			{roleCtx, "2", `{"roles":[{"role_key":"qa","name":"QA"}]}`},
			{ctx, "3", `{"roles":[]}`},
		} {
			next, sum := pkg(update.version, update.roles)
			plan, err = api.Preview(update.ctx, next, sum)
			require.NoError(t, err)
			require.Equal(t, "businessRoles", plan["visibility"])
			job, err := api.Install(update.ctx, next, sum, "update-roles-"+update.version, id, plan["planDigest"].(string))
			require.NoError(t, err)
			waitFor(t, job["jobId"].(string), repo.AsyncJobStatusSucceeded)
			row, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
			require.NoError(t, err)
			var app unsv2.AppData
			require.NoError(t, json.Unmarshal(row.Data, &app))
			require.ElementsMatch(t, []unsv2.Role{{ID: "operator", Name: "Current"}, {ID: "reviewer", Name: "审核员"}, {ID: "qa", Name: "QA"}}, app.Roles)
			require.Empty(t, app.Members)
		}
	})
}

func TestMCPBundleRoles(t *testing.T) {
	for _, bad := range []string{
		"", "null", "{}", `{"roles":null}`, `{"roles":[],"members":[]}`,
		`{"roles":[{"role_key":"qa","key":"other","name":"QA"}]}`,
		`{"roles":[{"role_key":"qa","name":"QA","members":["1"]}]}`,
		`{"roles":[{"role_key":"qa","name":"QA","groupIds":["32"]}]}`,
		`{"roles":[{"role_key":"qa","name":"QA"},{"key":"qa","name":"QA"}]}`,
		`{"roles":[{"role_key":"qa","role_name_i18n":{"invalid":"QA"}}]}`,
		`{"roles":[{"role_key":"qa","default_locale":"en-US","role_name_i18n":{}}]}`,
	} {
		_, err := readBundleRoles([]byte(bad))
		require.Error(t, err, bad)
	}
	roles, err := readBundleRoles([]byte(`{"roles":[
		{"key":"operator","name":{"en":"Operator","zh":"操作员"}},
		{"role_key":"qa","default_locale":"zh-CN","role_name_i18n":{"en-US":"QA","zh-CN":"质检"},"role_description_i18n":{"zh-CN":"检测"}}
	]}`))
	require.NoError(t, err)
	require.Equal(t, []BundleRole{{Key: "operator", Name: "Operator"}, {Key: "qa", Name: "质检", Description: "检测"}}, roles)
}

func TestMCPPortablePackage(t *testing.T) {
	for _, runtime := range []string{
		`{"entry":"server.mjs","driver":"docker"}`,
		`{"entry":"server.mjs","image":"custom"}`,
		`{"entry":"--option"}`,
	} {
		filename := writeBundleZip(t, map[string]string{
			"meta.json":    `{"name":"Local","runtime":` + runtime + `}`,
			"package.json": `{"name":"local"}`, "server.mjs": "", "--option": "",
		})
		_, err := inspectBundle(filename, true)
		require.Error(t, err)
	}
	require.Error(t, validateMCPConfiguration(&DeploymentConfiguration{AccessMode: "path", NetworkAlias: "custom"}))
	require.Error(t, validateMCPConfiguration(&DeploymentConfiguration{AccessMode: "path", Volumes: []Volume{{HostPath: "/data"}}}))
	require.NoError(t, validateMCPConfiguration(&DeploymentConfiguration{AccessMode: "path"}))
}
