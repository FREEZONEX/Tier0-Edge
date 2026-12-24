package mcpserver

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/appinstall"
	"backend/internal/domain/asset"
	"backend/internal/domain/auth"
	"backend/internal/domain/mcpoauth"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unsv2"
	"backend/internal/httpx"
	"backend/internal/mcpaccess"
	"backend/internal/permission"
	"backend/internal/repo"
	"backend/internal/testkit"
	"backend/internal/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Exercise real PKCE, grant lookup and MCP transport. Only the browser's
// already logged-in test user is injected directly.
func appToken(t *testing.T, oauth *mcpoauth.Service, resource string, extra ...string) string {
	t.Helper()
	return userToken(t, oauth, resource, append([]string{"uns.app.manage"}, extra...)...)
}

func userToken(t *testing.T, oauth *mcpoauth.Service, resource string, extra ...string) string {
	t.Helper()
	ctx := t.Context()
	const redirect = "http://127.0.0.1/callback"
	registration, err := oauth.Register(ctx, types.McpOAuthRegisterReq{RedirectUris: []string{redirect}})
	require.NoError(t, err)
	clientID := registration.(map[string]any)["client_id"].(string)
	verifier := strings.Repeat("v", 43)
	hash := sha256.Sum256([]byte(verifier))
	pending, browser, err := oauth.Begin(ctx, types.McpOAuthAuthorizeReq{ClientId: clientID, RedirectUri: redirect, Resource: resource, State: "local", ResponseType: "code", CodeChallenge: base64.RawURLEncoding.EncodeToString(hash[:]), CodeChallengeMethod: "S256"})
	require.NoError(t, err)
	scopes := append([]string{"uns.read"}, extra...)
	session := contextx.WithSubject(ctx, contextx.Subject{AuthType: "session", UserID: 1})
	decision, err := oauth.Decide(session, types.McpOAuthDecisionReq{RequestId: pending.RequestID, Allow: true, Scopes: scopes}, browser)
	require.NoError(t, err)
	callback, err := url.Parse(decision.(map[string]any)["redirectUri"].(string))
	require.NoError(t, err)
	token, err := oauth.Exchange(ctx, types.McpOAuthTokenReq{ClientId: clientID, Code: callback.Query().Get("code"), GrantType: "authorization_code", CodeVerifier: verifier, Resource: resource, RedirectUri: redirect})
	require.NoError(t, err)
	return token.(map[string]any)["access_token"].(string)
}

func localAppZIP(t *testing.T, version string) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, file := range []string{"server.mjs", "package.json", "meta.json", "index.html"} {
		contents, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "runtime", "native-app-examples", "hello", file))
		require.NoError(t, err)
		if file == "server.mjs" {
			contents = bytes.ReplaceAll(contents, []byte("node: process.version"), []byte("node: process.version, revision: '"+version+"'"))
		}
		if version == "roles" {
			contents = bytes.ReplaceAll(contents, []byte("tier0-native-hello"), []byte("tier0-role-check"))
			contents = bytes.ReplaceAll(contents, []byte("Native Hello"), []byte("Role Check"))
		}
		if version == "broken" {
			contents = bytes.ReplaceAll(contents, []byte("tier0-native-hello"), []byte("tier0-broken"))
			contents = bytes.ReplaceAll(contents, []byte("Native Hello"), []byte("Broken App"))
			if file == "server.mjs" {
				contents = []byte(`console.error("启动失败\n  detail=a&b <test>"); throw new Error("startup test")`)
			}
		}
		w, err := z.Create(file)
		require.NoError(t, err)
		_, err = w.Write(contents)
		require.NoError(t, err)
	}
	if version == "roles" {
		w, err := z.Create("roles.json")
		require.NoError(t, err)
		_, err = w.Write([]byte(`{"roles":[{"role_key":"operator","name":"Operators"}]}`))
		require.NoError(t, err)
	}
	if version == "kiosk" {
		w, err := z.Create("kiosk.json")
		require.NoError(t, err)
		_, err = w.Write([]byte(`{"schemaVersion":1,"views":[{"key":"line","entryPath":"/display","readPaths":["/private-events"]}]}`))
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	return buf.Bytes()
}

func TestLocalAppDeployment(t *testing.T) { testAppDeployment(t, "") }
func TestRemoteAppDeployment(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) { testAppDeployment(t, scheme) })
	}
}
func testAppDeployment(t *testing.T, scheme string) {
	t.Setenv("TIER0_RUNTIME_MODE", "native")
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is required")
	}
	store, _ := testkit.NewTestDB(t)
	ctx := t.Context()
	mux := http.NewServeMux()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scheme != "" {
			r.RemoteAddr = "192.0.2.10:54321"
			r = r.WithContext(httpx.WithAuthority(r.Context(), scheme, "tier0.example"))
		}
		mux.ServeHTTP(w, r)
	}))
	defer server.Close()
	config := config.MCPConf{PublicURL: server.URL + EndpointPath}
	if scheme != "" {
		config.PublicURL = scheme + "://tier0.example/site" + EndpointPath
	}
	oauth := mcpoauth.New(ctx, auth.New(ctx, uuid.NewString()), config)
	uns := unsv2.New(unsmeta.New(), oauth.RefreshSubject)
	files, err := asset.New(ctx, asset.Config{FileRoot: t.TempDir(), PublicBaseURL: server.URL})
	require.NoError(t, err)
	root := filepath.Join(t.TempDir(), "apps")
	secret := uuid.NewString()
	creds, err := appinstall.NewCredentials(root, secret, server.URL, uns)
	require.NoError(t, err)
	rt, err := appinstall.New(ctx, appinstall.Options{Root: root, ConfigurationKey: secret, Tools: appinstall.Tools{Node: node}, Repository: repo.NewAppInstallationRepo(store), Environment: creds.Environment, Validate: func(ctx context.Context, id string) error {
		_, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, false, "app")
		return err
	}})
	require.NoError(t, err)
	defer rt.Close()
	management, err := appinstall.NewManagement(ctx, rt, creds, uns, files, root)
	require.NoError(t, err)
	defer management.Close()
	service, err := New(uns, "test", config)
	require.NoError(t, err)
	service.SetNativeApps(management, files, nil, oauth.RefreshSubject)
	mux.HandleFunc(EndpointPath, oauth.Protect(permission.New(ctx), service.ServeHTTP))
	mux.HandleFunc(AppUploadPath, service.ServeAppUpload)
	limited := appToken(t, oauth, config.PublicURL)
	token := appToken(t, oauth, config.PublicURL, mcpaccess.AppDeployScope)
	other := appToken(t, oauth, config.PublicURL, mcpaccess.AppDeployScope)
	rpc := func(auth, method string, params any, forwarded bool) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(ctx, "POST", server.URL+EndpointPath, bytes.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+auth)
		if forwarded {
			req.Header.Set("X-Forwarded-For", "192.0.2.3")
		}
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		var payload struct {
			Result map[string]any
			Error  *struct {
				Code    int
				Message string
			}
		}
		require.NoError(t, json.NewDecoder(res.Body).Decode(&payload))
		require.Nil(t, payload.Error)
		return payload.Result
	}
	list := func(auth string, forwarded bool) []string {
		var names []string
		for _, tool := range rpc(auth, "tools/list", map[string]any{}, forwarded)["tools"].([]any) {
			names = append(names, tool.(map[string]any)["name"].(string))
		}
		return names
	}
	limitedTools := list(limited, false)
	for _, name := range []string{"app_import", "app_status", "app_logs", "app_start", "app_stop"} {
		require.NotContains(t, limitedTools, name)
	}
	require.Contains(t, list(token, false), "app_import")
	if scheme == "" {
		require.NotContains(t, list(token, true), "app_import")
	} else {
		require.Contains(t, list(token, true), "app_import")
	}
	call := func(auth, tool string, args any, success bool) map[string]any {
		t.Helper()
		result := rpc(auth, "tools/call", map[string]any{"name": tool, "arguments": args}, false)
		if !success {
			require.Equal(t, true, result["isError"], tool)
			return nil
		}
		if result["isError"] == true {
			t.Fatalf("%s rejected: %v", tool, result["content"])
		}
		out, ok := result["structuredContent"].(map[string]any)
		require.True(t, ok, tool)
		return out
	}
	post := func(ticket string, data []byte) int {
		req, err := http.NewRequestWithContext(ctx, "POST", server.URL+AppUploadPath, bytes.NewReader(data))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+ticket)
		req.Header.Set("Content-Type", "application/zip")
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		return res.StatusCode
	}

	requireKioskReview := func(t *testing.T, id, digest, replaceID string) {
		t.Helper()
		installCount := func() int64 {
			var count int64
			require.NoError(t, store.DB().Model(&repo.AsyncJob{}).Where("job_type = ?", repo.NativeAppInstallJob).Count(&count).Error)
			return count
		}
		before := installCount()
		for name, args := range map[string]any{
			"app_preview": appPreviewInput{UploadID: id},
			"app_import":  appImportInput{UploadID: id, PlanDigest: digest, ReplaceAppID: replaceID, Confirmed: true, IdempotencyKey: uuid.NewString()},
		} {
			res := rpc(token, "tools/call", map[string]any{"name": name, "arguments": args}, false)
			require.Equal(t, true, res["isError"], name)
			text := res["content"].([]any)[0].(map[string]any)["text"].(string)
			require.Contains(t, text, "INVALID_APP_REQUEST")
			require.Contains(t, text, "Use the App page")
			require.NotContains(t, text, "/private-events")
			require.NotContains(t, text, "/display")
			require.NotContains(t, text, "planDigest")
			require.NotContains(t, res, "structuredContent")
		}
		require.Equal(t, before, installCount())
	}
	t.Run("kiosk deployment directs the user to the App page", func(t *testing.T) {
		data := localAppZIP(t, "kiosk")
		upload := call(token, "app_upload", appUploadInput{SizeBytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), ZIPBase64: base64.StdEncoding.EncodeToString(data)}, true)
		requireKioskReview(t, upload["uploadId"].(string), strings.Repeat("a", 64), "")
	})
	var appID string
	for _, revision := range []string{"initial", "updated"} {
		data := localAppZIP(t, revision)
		in := appUploadInput{SizeBytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
		if appID != "" {
			in.ZIPBase64 = base64.StdEncoding.EncodeToString(data)
		}
		upload := call(token, "app_upload", in, true)
		previewArgs := appPreviewInput{UploadID: upload["uploadId"].(string)}
		if appID == "" {
			ticket := upload["ticket"].(string)
			call(token, "app_preview", previewArgs, false)
			path := filepath.Join(t.TempDir(), "local.zip")
			require.NoError(t, os.WriteFile(path, data, 0600))
			cmd := exec.CommandContext(ctx, node, filepath.Join("..", "..", "..", "..", "scripts", "mcp-app-upload.mjs"), path, "--mcp-url", server.URL+EndpointPath)
			cmd.Stdin = strings.NewReader(ticket)
			result, err := cmd.Output()
			require.NoError(t, err)
			require.Contains(t, string(result), in.SHA256)
			require.Equal(t, http.StatusUnauthorized, post(ticket, data))
		}
		call(other, "app_preview", previewArgs, false)
		preview := call(token, "app_preview", previewArgs, true)
		require.Equal(t, in.SHA256, preview["sha256"])
		require.Equal(t, appID, preview["existingAppId"])
		importArgs := appImportInput{UploadID: previewArgs.UploadID, PlanDigest: preview["planDigest"].(string), IdempotencyKey: uuid.NewString()}
		call(token, "app_import", importArgs, false)
		importArgs.Confirmed = true
		if appID != "" {
			call(token, "app_import", importArgs, false)
			importArgs.ReplaceAppID = appID
		}
		installed := call(token, "app_import", importArgs, true)
		if appID != "" {
			require.Equal(t, appID, installed["appId"])
		}
		appID = installed["appId"].(string)
		job := appStatusInput{JobID: installed["jobId"].(string)}
		call(other, "app_status", job, false)
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			state := call(token, "app_status", job, true)
			if state["status"] == "succeeded" {
				break
			}
			if state["status"] == "failed" || time.Now().After(deadline) {
				t.Fatalf("test installation failed at stage %v", state["stage"])
			}
		}
		require.Equal(t, job.JobID, call(token, "app_import", importArgs, true)["jobId"])
		target := appTarget{AppID: appID}
		if revision == "initial" {
			// Re-register the same administrator after installation. Only the App
			// is shared across grants, never uploads, import attempts or job logs.
			require.Contains(t, call(token, "app_logs", job, true), "logs")
			token = appToken(t, oauth, config.PublicURL, mcpaccess.AppDeployScope)
			call(token, "app_preview", previewArgs, false)
			call(token, "app_import", importArgs, false)
			call(token, "app_status", job, false)
			call(token, "app_logs", job, false)
		}
		status := call(token, "app_status", target, true)
		require.Equal(t, true, status["running"])
		require.Equal(t, true, status["healthy"])
		require.Equal(t, preview["version"], status["version"])
		require.Equal(t, in.SHA256, status["sha256"])
		require.Equal(t, "/apps/"+appID+"/", status["url"])
		check := func() {
			address, _, err := rt.Upstream(appID)
			require.NoError(t, err)
			resp, err := server.Client().Get(address.String() + status["url"].(string) + "api/info")
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var info struct{ AppID, Revision, Node string }
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&info))
			require.Equal(t, appID, info.AppID)
			require.Equal(t, revision, info.Revision)
			t.Logf("MCP %s, HTTP %d, Node %s", revision, resp.StatusCode, info.Node)
		}
		check()
		call(other, "app_logs", job, false)
		call(token, "app_logs", appStatusInput{JobID: job.JobID, AppID: appID}, false)
		require.Contains(t, call(token, "app_logs", target, true), "logs")
		require.Equal(t, false, call(token, "app_stop", target, true)["running"])
		require.Equal(t, true, call(token, "app_start", target, true)["running"])
		check()
	}

	t.Run("kiosk added after ordinary preview", func(t *testing.T) {
		plain := localAppZIP(t, "remove-screen")
		upload := call(token, "app_upload", appUploadInput{SizeBytes: int64(len(plain)), SHA256: fmt.Sprintf("%x", sha256.Sum256(plain))}, true)
		ticket := upload["ticket"].(string)
		require.Equal(t, http.StatusNoContent, post(ticket, plain))
		require.Equal(t, http.StatusUnauthorized, post(ticket, plain))
		id := upload["uploadId"].(string)
		preview := call(token, "app_preview", appPreviewInput{UploadID: id}, true)
		require.Equal(t, appID, preview["existingAppId"])

		// Publish a kiosk release via the App page before confirming the old plan.
		page := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{
			"uns.read": {}, "uns.write": {}, "uns.app.read": {}, "uns.app.manage": {}, "uns.app.credentials": {}, "asset.file.upload": {},
		}})
		screen := localAppZIP(t, "kiosk")
		file, err := files.UploadContent(page, asset.UploadContentCommand{
			FileName: "screen.zip", ContentType: "application/zip", Size: int64(len(screen)), UserID: 1, Reader: bytes.NewReader(screen),
		})
		require.NoError(t, err)
		job, err := management.Install(page, appinstall.InstallRequest{FileID: file["filePath"].(string), AppID: appID, IdempotencyKey: uuid.NewString()})
		require.NoError(t, err)
		var state map[string]any
		require.Eventually(t, func() bool {
			state, err = management.Job(page, job["jobId"].(string))
			return err == nil && (state["status"] == repo.AsyncJobStatusSucceeded || state["status"] == repo.AsyncJobStatusFailed)
		}, 30*time.Second, 100*time.Millisecond)
		require.Equal(t, repo.AsyncJobStatusSucceeded, state["status"], "%v", state["error"])

		requireKioskReview(t, id, preview["planDigest"].(string), appID)
		row, err := repo.NewAppInstallationRepo(store).Get(ctx, appID)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(screen)), row.PackageSHA256)
		require.Contains(t, string(row.Manifest), "/private-events")
		status := call(token, "app_status", appTarget{AppID: appID}, true)
		require.Equal(t, row.PackageSHA256, status["sha256"])
		require.Equal(t, true, status["running"])
	})
	broken := localAppZIP(t, "broken")
	upload := call(token, "app_upload", appUploadInput{SizeBytes: int64(len(broken)), SHA256: fmt.Sprintf("%x", sha256.Sum256(broken)), ZIPBase64: base64.StdEncoding.EncodeToString(broken)}, true)
	preview := call(token, "app_preview", appPreviewInput{UploadID: upload["uploadId"].(string)}, true)
	bad := call(token, "app_import", appImportInput{UploadID: upload["uploadId"].(string), PlanDigest: preview["planDigest"].(string), Confirmed: true, IdempotencyKey: uuid.NewString()}, true)
	job := appStatusInput{JobID: bad["jobId"].(string)}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		state := call(token, "app_status", job, true)
		if state["status"] == "failed" {
			require.NotEmpty(t, state["error"])
			break
		}
		if state["status"] == "succeeded" || time.Now().After(deadline) {
			t.Fatalf("expected startup failure, got %v", state["status"])
		}
	}
	call(other, "app_logs", job, false)
	logs := call(token, "app_logs", job, true)
	require.NotEmpty(t, logs["error"])
	logText := strings.ReplaceAll(logs["logs"].(string), "\r\n", "\n")
	require.Contains(t, logText, "启动失败\n  detail=a&b <test>\n")
	require.Contains(t, logText, "Error: startup test\n    at ")
	rolesToken := appToken(t, oauth, config.PublicURL, mcpaccess.AppDeployScope, mcpaccess.AppRolesScope)
	secondGrant := appToken(t, oauth, config.PublicURL, mcpaccess.AppDeployScope, mcpaccess.AppRolesScope)
	roleTools := list(rolesToken, false)
	deployTools := list(token, false)
	proxiedTools := list(rolesToken, true)
	for _, name := range []string{"list_business_roles", "sync_business_roles", "list_app_role_members", "assign_app_roles"} {
		require.Contains(t, roleTools, name)
		require.NotContains(t, deployTools, name)
		if scheme == "" {
			require.NotContains(t, proxiedTools, name)
		} else {
			require.Contains(t, proxiedTools, name)
		}
	}
	testLocalAppRoles(t, store, rolesToken, secondGrant, token, call)

	data := localAppZIP(t, "revoked")
	in := appUploadInput{SizeBytes: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	wrong := call(token, "app_upload", in, true)
	require.Equal(t, http.StatusUnprocessableEntity, post(wrong["ticket"].(string), make([]byte, len(data))))
	pending := call(token, "app_upload", in, true)
	subject, err := oauth.Authenticate(httptest.NewRequest("POST", config.PublicURL, nil), token)
	require.NoError(t, err)
	_, err = oauth.RevokeGrant(contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session"}), subject.MCPGrantID)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, post(pending["ticket"].(string), data))
}

func testLocalAppRoles(t *testing.T, store *repo.Store, token, other, deployOnly string, call func(string, string, any, bool) map[string]any) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, store.DB().Exec("INSERT INTO sys_user_info(user_id,user_name,nick_name,password,status) VALUES (11,'role-member','Test Member','unused-test-hash',1)").Error)
	require.NoError(t, store.DB().Exec("INSERT INTO sys_workspace_user(id,workspace_id,user_id,role_id,role_code) VALUES(101,1,11,2,'operator')").Error)
	require.NoError(t, store.DB().Exec("INSERT INTO sys_user_group(id,group_name) VALUES(32,'Quality')").Error)
	require.NoError(t, store.DB().Exec("INSERT INTO sys_user_group_member(user_id,group_id) VALUES(11,32)").Error)
	require.NoError(t, repo.SaveBusinessRole(ctx, repo.BusinessRole{Key: "separate", Name: "Other team", UserIDs: []string{"11"}, GroupIDs: []string{}}))
	raw := localAppZIP(t, "roles")
	pkg := appUploadInput{SizeBytes: int64(len(raw)), SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)), ZIPBase64: base64.StdEncoding.EncodeToString(raw)}
	limited := call(deployOnly, "app_upload", pkg, true)
	call(deployOnly, "app_preview", appPreviewInput{UploadID: limited["uploadId"].(string)}, false)
	uploaded := call(token, "app_upload", pkg, true)
	uploadID := uploaded["uploadId"].(string)
	plan := call(token, "app_preview", appPreviewInput{UploadID: uploadID}, true)
	require.Equal(t, "businessRoles", plan["visibility"])
	require.NotEmpty(t, plan["rolePlan"])
	task := call(token, "app_import", appImportInput{UploadID: uploadID, PlanDigest: plan["planDigest"].(string), Confirmed: true, IdempotencyKey: uuid.NewString()}, true)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		state := call(token, "app_status", appStatusInput{JobID: task["jobId"].(string)}, true)
		if state["status"] == "succeeded" {
			break
		}
		if state["status"] == "failed" || time.Now().After(deadline) {
			t.Fatalf("role install failed at %v: %v", state["stage"], state["error"])
		}
	}
	id := task["appId"].(string)
	checkAccess := func(want bool) {
		t.Helper()
		_, err := unsv2.ResolveNativeAppRoles(ctx, id, 11)
		if want {
			require.NoError(t, err)
		} else {
			require.ErrorIs(t, err, unsv2.ErrNativeAppAccess)
		}
	}
	checkAccess(false)
	sync := roleSyncInput{AppID: id, Roles: []appinstall.BundleRole{{Key: "reviewer", Name: "Reviewers"}}, DryRun: true}
	call(token, "sync_business_roles", sync, true)
	lookup := func() float64 {
		return call(token, "list_business_roles", roleCatalogInput{Search: "reviewer"}, true)["total"].(float64)
	}
	require.Zero(t, lookup())
	sync.DryRun = false
	require.NotEmpty(t, call(other, "sync_business_roles", sync, true)["roleKeys"])
	require.Equal(t, 1., lookup())
	require.Empty(t, call(token, "sync_business_roles", sync, true)["roleKeys"])
	user := roleMemberInput{AppID: id, Search: "role-member"}
	require.Equal(t, call(token, "list_app_role_members", user, true)["items"], call(other, "list_app_role_members", user, true)["items"])
	target := func(in roleMemberInput) map[string]any {
		t.Helper()
		items := call(token, "list_app_role_members", in, true)["items"].([]any)
		require.Len(t, items, 1)
		return items[0].(map[string]any)
	}
	require.Equal(t, "11", target(user)["targetId"])
	group := roleMemberInput{AppID: id, TargetType: "group", Search: "Quality"}
	require.Equal(t, "32", target(group)["targetId"])
	grant := roleAssignmentInput{AppID: id, TargetType: "user", TargetID: "11", Action: "grant", RoleKeys: []string{"operator"}, DryRun: true}
	require.NotEmpty(t, call(token, "assign_app_roles", grant, true)["affectedApps"])
	checkAccess(false)
	grant.DryRun = false
	for _, bad := range [][]string{{"separate"}, {"operator", "operator"}, {"operator", "unknown"}} {
		invalid := grant
		invalid.RoleKeys = bad
		call(token, "assign_app_roles", invalid, false)
	}
	checkAccess(false)
	call(other, "assign_app_roles", grant, true)
	require.Empty(t, call(token, "assign_app_roles", grant, true)["changedRoleKeys"])
	checkAccess(true)
	byGroup := roleAssignmentInput{AppID: id, TargetType: "group", TargetID: "32", RoleKeys: []string{"reviewer"}, Action: "grant"}
	call(token, "assign_app_roles", byGroup, true)
	require.ElementsMatch(t, []string{"operator", "reviewer"}, target(user)["effectiveRoleKeys"])
	grant.Action = "revoke"
	call(token, "assign_app_roles", grant, true)
	checkAccess(true)
	member := target(user)
	require.Empty(t, member["directRoleKeys"])
	require.NotEmpty(t, member["inherited"])
	require.ElementsMatch(t, []string{"reviewer"}, member["effectiveRoleKeys"])
	byGroup.Action = "revoke"
	call(token, "assign_app_roles", byGroup, true)
	checkAccess(false)
	remaining, err := repo.UserBusinessRoles(ctx, 11)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"separate": "Other team"}, remaining)
}
