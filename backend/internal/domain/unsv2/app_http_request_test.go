package unsv2_test

// 真实 PostgreSQL、APIKey 中间件、App 授权及 HTTP 服务验证厂商自定义请求。
// 测试只使用自有脚本的进程内执行器；不跳过权限、凭据、Source 范围或网络检查。
import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/mcpoauth"
	"backend/internal/domain/mcpserver"
	"backend/internal/domain/sourcestream"
	controlhandlers "backend/internal/handler/openapi/v1/operationresource"
	requesthandlers "backend/internal/handler/openapi/v2/streamrequests"
	"backend/internal/repo"
	"backend/internal/svc/svctest"
	"backend/internal/testkit/scripttest"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/rest/pathvar"
	"gorm.io/gorm"
)

func startAppHTTPFixture(t *testing.T, fixture *httptest.Server) {
	t.Helper()
	// A test container on an isolated Docker network can use a peer that
	// forwards HOST:PORT back to the runner on the same port. No Docker socket
	// is needed inside the runner and the Source sees a real remote address.
	relay := strings.TrimSpace(os.Getenv("TEST_APP_HTTP_RELAY"))
	var bind string
	if relay != "" {
		peer, err := net.ResolveTCPAddr("tcp4", relay)
		require.NoError(t, err)
		require.True(t, peer.IP.IsPrivate() && peer.Port > 0, "expected private relay HOST:PORT")
		host, err := os.Hostname()
		require.NoError(t, err)
		bind = net.JoinHostPort(host, strconv.Itoa(peer.Port))
	} else {
		gateway, err := exec.Command("docker", "network", "inspect", "bridge", "--format", `{{(index .IPAM.Config 0).Gateway}}`).Output()
		require.NoError(t, err, "App HTTP integration requires a Docker bridge")
		bind = net.JoinHostPort(strings.TrimSpace(string(gateway)), "0")
	}
	listener, err := net.Listen("tcp4", bind)
	require.NoError(t, err)
	require.NoError(t, fixture.Listener.Close())
	fixture.Listener = listener
	fixture.Start()
	t.Cleanup(fixture.Close)
	if relay != "" {
		fixture.URL = "http://" + relay
		return
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	proxy := `const net=require('net');net.createServer(c=>{const u=net.connect(Number(process.argv[1]),'host.docker.internal');c.pipe(u).pipe(c);c.on('error',()=>u.destroy());u.on('error',()=>c.destroy())}).listen(8080,'0.0.0.0');`
	command := exec.Command("docker", "run", "--detach", "--rm", "--pull=never", "--network", "bridge", "--add-host", "host.docker.internal:host-gateway", "node:22-alpine", "node", "-e", proxy, port)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "HTTP fixture relay requires the local node:22-alpine image: %s", output)
	container := strings.TrimSpace(string(output))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", container).Run() })
	output, err = exec.Command("docker", "inspect", "--format", `{{(index .NetworkSettings.Networks "bridge").IPAddress}}`, container).Output()
	require.NoError(t, err)
	address := net.JoinHostPort(strings.TrimSpace(string(output)), "8080")
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", address, 200*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 10*time.Second, 100*time.Millisecond)
	fixture.URL = "http://" + address
}

func TestUserRequestGrantReportsCurrentRBACWithoutCreatingGrant(t *testing.T) {
	a := newAppAPI(t)
	ctx := context.Background()
	managerActions := []string{"uns.write", "stream.requests.manage", "stream.requests.read", "stream.requests.invoke", "stream.requests.write"}
	_, manager, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "user-grant-manager", 0, 1, "full_access", "internal", "service", managerActions)
	require.NoError(t, err)
	publisher := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{"uns.stream.manage": {}, "uns.read": {}, "uns.write": {}}})
	runtime := sourcestream.New(nil, documentTestExecutor{scripttest.New(t)}, "")
	t.Cleanup(runtime.Close)
	runtime.SetProgramAuthorityResolver(a.svc.App.Auth.ResolveProgramAuthority)
	a.svc.App.SourceStream = runtime
	require.NoError(t, runtime.StartProgramExecutions(publisher))
	script := `module.exports=api=>api.stream.onRequest({id:"run",request:{code:"user.echo",name:"User echo",contractVersion:"1",inputSchema:{},outputSchema:{},sideEffect:"read",idempotency:"optional",timeoutMs:3000}},ctx=>({echo:ctx.input}));`
	stream, err := runtime.SaveStream(publisher, 0, 0, object{"name": "User RBAC request", "script": object{"code": script, "timeoutMs": 3000}})
	require.NoError(t, err)
	_, err = runtime.Deploy(publisher, stream["id"].(int64), stream["revision"].(int64), 0, 0)
	require.NoError(t, err)
	// Management is an immutable metadata read, independent of a healthy
	// worker, external Source or even a configured execution service pointer.
	a.svc.App.UnsV2.SetSourceRuntime(nil)
	query := object{"code": "user.echo", "principalKind": "user", "principalID": "1"}
	view := a.post(manager, "stream-requests/grants/get", query, 200)
	require.Equal(t, "user", view["principalKind"])
	require.Equal(t, "1", view["principalID"])
	require.EqualValues(t, 1, view["recipientEligible"])
	require.ElementsMatch(t, []any{"stream.requests.read", "stream.requests.invoke", "stream.requests.write"}, view["recipientActions"])
	require.EqualValues(t, 2, view["activationSupported"])
	require.EqualValues(t, 2, view["registered"])
	require.EqualValues(t, 2, view["active"])
	require.EqualValues(t, 0, view["revision"])
	require.Empty(t, view["actions"])
	require.Empty(t, view["targets"])
	require.Len(t, view["bindingDigest"], 64)
	require.Len(t, view["snapshotToken"], 134)
	activation := object{"code": "user.echo", "principalKind": "user", "principalID": "1", "active": 1,
		"actions": []string{"stream.requests.invoke"}, "expectedBindingDigest": view["bindingDigest"], "expectedCodeRevision": 0, "targetRevisions": []any{}}
	denied := a.post(manager, "stream-requests/grants/set", activation, 403)
	require.Equal(t, "FORBIDDEN", denied["error"].(object)["code"])
	a.post(manager, "stream-requests/grants/set", object{"code": "user.echo", "principalKind": "user", "principalID": "1", "active": 2,
		"actions": []any{}, "expectedSnapshotToken": view["snapshotToken"]}, 404)
	for _, id := range []string{"0", "01", "not-a-user", "11111111-1111-4111-8111-111111111111"} {
		a.post(manager, "stream-requests/grants/get", object{"code": "user.echo", "principalKind": "user", "principalID": id}, 422)
	}
	_, narrowManager, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "narrow-user-grant-manager", 0, 1, "full_access", "internal", "service", []string{"uns.write", "stream.requests.manage", "stream.requests.read"})
	require.NoError(t, err)
	narrow := a.post(narrowManager, "stream-requests/grants/get", query, 200)
	require.Equal(t, []any{"stream.requests.read"}, narrow["recipientActions"], "manager authority cannot be lent to a recipient")
	db := a.svc.App.Store.CommonDB()
	require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 0).Error)
	view = a.post(manager, "stream-requests/grants/get", query, 200)
	require.EqualValues(t, 2, view["recipientEligible"])
	require.Empty(t, view["recipientActions"])
	require.NoError(t, db.Model(&repo.User{}).Where("user_id=1").Update("status", 1).Error)
	view = a.post(manager, "stream-requests/grants/get", query, 200)
	require.EqualValues(t, 1, view["recipientEligible"])
	missing := a.post(manager, "stream-requests/grants/get", object{"code": "user.echo", "principalKind": "user", "principalID": "9999999"}, 200)
	require.EqualValues(t, 2, missing["recipientEligible"])
	require.Empty(t, missing["recipientActions"])
	var persisted int64
	require.NoError(t, a.svc.App.Store.UnsDB().Model(&repo.UnsMeta{}).Where("kind='task' AND data->>'type'='streamRequestGrant'").Count(&persisted).Error)
	require.Zero(t, persisted, "GET, activation rejection and absent revocation never create user grant rows")
}

func TestNativeAppVendorHTTPReadWriteGrant(t *testing.T) {
	a := newAppAPI(t)
	ctx := svctest.CtxWithUser(1)
	resources := []string{"uns.read", "uns.write", "uns.source", "uns.source.manage", "uns.source.credentials", "uns.app.manage", "uns.app.credentials", "uns.stream.manage", "uns.stream.execute", "stream.requests.manage", "stream.requests.read", "stream.requests.invoke", "stream.requests.write"}
	_, manager, err := repo.NewAPIKeyRepo(ctx).CreateAPIKey(ctx, "http-request-manager", 1, 1, "full_access", "external", "personal", resources)
	require.NoError(t, err)
	readPermissions := []string{"stream.requests.read", "stream.requests.invoke"}
	writePermissions := append(append([]string{}, readPermissions...), "stream.requests.write")
	createApp := func(id string, permissions []string) string {
		t.Helper()
		doc := appDocument(nil)
		doc["collections"] = []object{}
		doc["streamInteraction"] = object{"version": "cloud-hosted-app-stream/v1", "status": "active", "platformPermissions": permissions}
		raw, err := json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, a.svc.App.Store.UnsDB().Create(&repo.UnsMeta{Kind: "app", ID: id, Revision: 1, Data: raw}).Error)
		require.NoError(t, a.svc.App.Store.CommonDB().Create(&repo.AppInstallation{AppID: id, Name: "HTTP fixture App", ReleaseID: "release", Manifest: json.RawMessage(`{}`), Stage: "ready", Status: "running", DesiredState: "running"}).Error)
		return a.post(manager, "apps/keys/create", object{"appId": id, "name": "http-client-" + id}, 200)["apiKey"].(string)
	}
	const readAppID = "bfa6388b-4717-4098-9d58-6b282807de15"
	const writeAppID = "3bfa2691-8a1d-436a-9265-938097eae2c8"
	readKey := createApp(readAppID, readPermissions)
	writeKey := createApp(writeAppID, writePermissions)

	var gets, heads, writes, invalidHeaders atomic.Int32
	const apiKey = "plex-app-http-fixture-secret"
	const cursor = "%24skiptoken=a%2Bb%2fc%3D&tag=one&tag=two"
	fixture := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("X-Plex-Connect-Api-Key") != apiKey || request.Header.Get("X-Plex-Connect-Tenant-Id") != "fixture-tenant" || request.Header.Get("X-Plex-Connect-Customer-Id") != "123456" {
			invalidHeaders.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch request.Method {
		case http.MethodGet:
			gets.Add(1)
			require.Equal(t, "/api/custom/pages", request.URL.Path)
			if request.URL.RawQuery == "" {
				_ = json.NewEncoder(w).Encode(object{"nextLink": "http://" + request.Host + "/api/custom/pages?" + cursor, "page": 1})
				return
			}
			require.Equal(t, cursor, request.URL.RawQuery)
			_ = json.NewEncoder(w).Encode(object{"page": 2})
		case http.MethodHead:
			heads.Add(1)
			require.Equal(t, "/api/custom/status", request.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		case http.MethodPost:
			writes.Add(1)
			require.Equal(t, "/api/custom/action", request.URL.Path)
			var input object
			require.NoError(t, json.NewDecoder(request.Body).Decode(&input))
			require.Equal(t, "fixture", input["value"])
			_ = json.NewEncoder(w).Encode(object{"accepted": true})
		default:
			t.Errorf("unexpected vendor method %s", request.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	startAppHTTPFixture(t, fixture)

	publisher := contextx.Subject{UserID: 1, AuthType: "session", ResourceKeys: map[string]struct{}{}}
	for _, permission := range resources {
		publisher.ResourceKeys[permission] = struct{}{}
	}
	publishCtx := contextx.WithSubject(ctx, publisher)
	runtime := sourcestream.New(nil, documentTestExecutor{scripttest.New(t)}, base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Cleanup(runtime.Close)
	runtime.SetProgramAuthorityResolver(a.svc.App.Auth.ResolveProgramAuthority)
	a.svc.App.SourceStream = runtime
	a.svc.App.UnsV2.SetSourceRuntime(runtime)
	require.NoError(t, runtime.StartProgramExecutions(publishCtx))
	source, err := runtime.CreateSource(publishCtx, sourcestream.SourceDefinition{Name: "Plex custom App", Protocol: sourcestream.HTTP, SourceType: "plex-mes", RuntimeLocation: "local", Endpoint: fixture.URL + "/api/", HTTP: &sourcestream.HTTPConnection{Authentication: "custom", Parameters: map[string]any{"tenantId": "fixture-tenant", "pcn": "123456"}}}, 0)
	require.NoError(t, err)
	source, err = runtime.SaveCredential(publishCtx, source["id"].(int64), source["revision"].(int64), sourcestream.Credential{Kind: "custom", Values: map[string]string{"apiKey": apiKey}}, "")
	require.NoError(t, err)
	_, err = repo.NewSourceStreamRepo(a.svc.App.Store).ChangeSource(publishCtx, source["id"].(int64), source["revision"].(int64), func(_ *gorm.DB, row *repo.Source) error { row.Health = "healthy"; return nil })
	require.NoError(t, err)
	script := fmt.Sprintf(`module.exports=api=>{
 const source=api.sources.use({id:%q,resources:[]});
 const request=(code,effect)=>({code,name:code,contractVersion:"1",inputSchema:{},outputSchema:{},sideEffect:effect,idempotency:effect==="read"?"optional":"required",timeoutMs:3000});
 api.stream.onRequest({id:"pages",request:request("app.plex.pages","read")},async()=>{const first=await source.request({method:"GET",path:"custom/pages"});const second=await source.request({method:"GET",path:first.data.nextLink});return {page:second.data.page};});
 api.stream.onRequest({id:"head",request:request("app.plex.head","read")},async()=>{const response=await source.request({method:"HEAD",path:"custom/status"});return {status:response.status};});
 api.stream.onRequest({id:"denied",request:request("app.plex.denied","read")},async()=>{try {await source.request({method:"POST",path:"custom/action",json:{value:"fixture"}});} catch(e) {return {caught:true};}return {unexpected:true};});
 api.stream.onRequest({id:"write",request:request("app.plex.write","write")},async()=>{const response=await source.request({method:"POST",path:"custom/action",json:{value:"fixture"}});return response.data;});
};`, strconv.FormatInt(source["id"].(int64), 10))
	stream, err := runtime.SaveStream(publishCtx, 0, 0, object{"name": "App vendor HTTP", "script": object{"code": script, "timeoutMs": 3000}})
	require.NoError(t, err)
	_, err = runtime.Deploy(publishCtx, stream["id"].(int64), stream["revision"].(int64), 0, 0)
	require.NoError(t, err)
	grant := func(appID, code string, active int, actions []string) object {
		t.Helper()
		view := a.post(manager, "stream-requests/grants/get", object{"code": code, "principalKind": "app", "principalID": appID}, 200)
		if active == 1 {
			require.EqualValues(t, 1, view["activationSupported"], "%v", view)
		}
		return a.post(manager, "stream-requests/grants/set", object{"code": code, "principalKind": "app", "principalID": appID, "active": active, "actions": actions, "expectedSnapshotToken": view["snapshotToken"]}, 200)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /openapi/v2/stream-requests/{requestCode}/invoke", a.svc.ApiKeyAuth(func(w http.ResponseWriter, r *http.Request) {
		requesthandlers.StreamRequestInvokeHandler(a.svc)(w, pathvar.WithVars(r, map[string]string{"requestCode": r.PathValue("requestCode")}))
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	call := func(key, code, idempotency string, expected int) object {
		t.Helper()
		payload := object{"input": object{}}
		if idempotency != "" {
			payload["idempotencyKey"] = idempotency
		}
		raw, err := json.Marshal(payload)
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+"/openapi/v2/stream-requests/"+code+"/invoke", bytes.NewReader(raw))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-API-Key", key)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		var value object
		require.NoError(t, json.NewDecoder(response.Body).Decode(&value))
		require.Equal(t, expected, response.StatusCode, "%v", value)
		return value
	}

	call(readKey, "app.plex.pages", "", 403)
	require.Zero(t, gets.Load())
	for _, code := range []string{"app.plex.pages", "app.plex.head", "app.plex.denied"} {
		view := grant(readAppID, code, 1, readPermissions)
		require.NotContains(t, view["recipientActions"], "stream.requests.write")
	}
	call(readKey, "app.plex.pages", "", 200)
	require.EqualValues(t, 2, gets.Load(), "脚本明确发起两页；无需写权限或幂等键")
	call(readKey, "app.plex.head", "", 200)
	require.EqualValues(t, 1, heads.Load())
	call(readKey, "app.plex.denied", "", 502)
	require.Zero(t, writes.Load(), "只读脚本不能 catch POST 拒绝后伪装成功")

	grant(writeAppID, "app.plex.write", 1, readPermissions)
	call(writeKey, "app.plex.write", "write-once", 403)
	require.Zero(t, writes.Load(), "App 平台写能力不能代替该请求的写授权")
	grant(writeAppID, "app.plex.write", 1, writePermissions)
	call(writeKey, "app.plex.write", "write-once", 200)
	require.EqualValues(t, 1, writes.Load())
	require.Equal(t, true, call(writeKey, "app.plex.write", "write-once", 200)["replayed"])
	require.EqualValues(t, 1, writes.Load(), "完成的写调用重放不能再次请求厂商")
	grant(writeAppID, "app.plex.write", 2, []string{})
	call(writeKey, "app.plex.write", "write-once", 403)
	call(writeKey, "app.plex.write", "after-revoke", 403)
	require.EqualValues(t, 1, writes.Load())
	require.Zero(t, invalidHeaders.Load(), "所有请求自动复用 Source 的 Plex 三认证头")
}

func TestEnterpriseKeyAuthorityHTTP(t *testing.T) {
	a := newAppAPI(t)
	ctx := svctest.CtxWithUser(1)
	keys := repo.NewAPIKeyRepo(ctx)
	scopes := []string{"uns.read", "uns.write", "stream.requests.invoke", "stream.requests.write"}
	_, reader, err := keys.CreateAPIKey(ctx, "request-reader", 1, 1, "read_only", "external", "personal", scopes)
	require.NoError(t, err)
	writerRow, writer, err := keys.CreateAPIKey(ctx, "request-writer", 0, 1, "data_writer", "internal", "service", scopes)
	require.NoError(t, err)
	_, empty, err := keys.CreateAPIKey(ctx, "empty-full-access", 1, 1, "full_access", "external", "personal", []string{})
	require.NoError(t, err)
	_, manager, err := keys.CreateAPIKey(ctx, "metadata-manager", 1, 1, "full_access", "external", "personal", []string{"uns.read", "uns.write", "uns.manage"})
	require.NoError(t, err)
	a.post(reader, "metadata:find", object{"kind": "collection"}, 200)
	a.post(empty, "metadata:find", object{"kind": "collection"}, 403)
	doc := object{"kind": "directory", "id": "authority-dir", "data": object{"name": "Authority"}}
	a.post(writer, "metadata", doc, 403)
	a.post(a.admin, "metadata", doc, 200)
	a.post(a.admin, "metadata", object{"kind": "collection", "id": "authority-data",
		"data": object{"name": "Authority data", "recordSchema": object{"type": "object"}}}, 200)

	publisher := contextx.WithSubject(ctx, contextx.Subject{UserID: 1, AuthType: "session",
		ResourceKeys: map[string]struct{}{"uns.stream.manage": {}, "uns.read": {}, "uns.write": {}}})
	runtime := sourcestream.New(nil, documentTestExecutor{scripttest.New(t)}, "")
	t.Cleanup(runtime.Close)
	runtime.SetProgramAuthorityResolver(a.svc.App.Auth.ResolveProgramAuthority)
	a.svc.App.SourceStream = runtime
	require.NoError(t, runtime.StartProgramExecutions(publisher))
	const cursor = "cursor=a%2Bb%3D&tag=one&tag=two"
	var pages atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		if r.URL.Path != "/api/pages" || r.Method != http.MethodGet {
			http.Error(w, "invalid page request", 400)
			return
		}
		if r.URL.RawQuery == "" {
			_ = json.NewEncoder(w).Encode(object{"nextLink": "http://" + r.Host + "/api/pages?" + cursor})
			return
		}
		if r.URL.RawQuery != cursor {
			http.Error(w, "cursor changed", 400)
			return
		}
		_ = json.NewEncoder(w).Encode(object{"page": 2})
	}))
	startAppHTTPFixture(t, upstream)
	publisherActor, _ := contextx.SubjectFrom(publisher)
	publisherActor.ResourceKeys["uns.source"] = struct{}{}
	publisherActor.ResourceKeys["uns.source.manage"] = struct{}{}
	source, err := runtime.CreateSource(publisher, sourcestream.SourceDefinition{Name: "Request pagination",
		Protocol: sourcestream.HTTP, RuntimeLocation: "local", Endpoint: upstream.URL + "/api/", HTTP: &sourcestream.HTTPConnection{Authentication: "none"}}, 0)
	require.NoError(t, err)
	sourceID := source["id"].(int64)
	_, err = repo.NewSourceStreamRepo(ctx).ChangeSource(ctx, sourceID, source["revision"].(int64), func(_ *gorm.DB, row *repo.Source) error {
		row.Health = "healthy"
		return nil
	})
	require.NoError(t, err)
	script := fmt.Sprintf(`module.exports=api=>{
	  const output=api.uns.use({collectionId:"authority-data",access:"write"});
	  const source=api.sources.use({id:%q,resources:[]});
	  api.stream.onRequest({id:"read",request:{code:"authority.read",name:"Read",contractVersion:"1",inputSchema:{},outputSchema:{},sideEffect:"read",idempotency:"optional",timeoutMs:5000}},async ()=>{
	    const first = await source.request({method:"GET",path:"pages"});
	    const second = await source.request({method:"GET",path:first.data.nextLink});
	    return second.data;
	  });
	  api.stream.onRequest({id:"write",request:{code:"authority.write",name:"Write",contractVersion:"1",inputSchema:{},outputSchema:{},sideEffect:"write",idempotency:"required",timeoutMs:5000}},async ctx=>{
	    await output.write({recordId:ctx.input.value,record:{value:ctx.input.value}});
	    return ctx.input;
	  });
	};`, strconv.FormatInt(sourceID, 10))
	stream, err := runtime.SaveStream(publisher, 0, 0, object{"name": "Request authorization", "script": object{"code": script, "timeoutMs": 5000}})
	require.NoError(t, err)
	_, err = runtime.Deploy(publisher, stream["id"].(int64), stream["revision"].(int64), 0, 0)
	require.NoError(t, err)

	mux := http.NewServeMux()
	mcpConfig := config.MCPConf{}
	mcpAPI, err := mcpserver.New(a.svc.App.UnsV2, "test", mcpConfig)
	require.NoError(t, err)
	mcpAuth := mcpoauth.New(ctx, a.svc.App.Auth, mcpConfig)
	mux.HandleFunc("POST /mcp", mcpAuth.Protect(a.svc.App.Permission, mcpAPI.ServeHTTP))
	mux.HandleFunc("POST /openapi/v2/stream-requests/{code}/invoke", a.svc.ApiKeyAuth(func(w http.ResponseWriter, r *http.Request) {
		requesthandlers.StreamRequestInvokeHandler(a.svc)(w, pathvar.WithVars(r, map[string]string{"requestCode": r.PathValue("code")}))
	}))
	mux.HandleFunc("POST /openapi/v1/controls/{code}/invocations/get", a.svc.FleetAuth(func(w http.ResponseWriter, r *http.Request) {
		controlhandlers.OperationResourceInvocationHandler(a.svc)(w, pathvar.WithVars(r, map[string]string{"controlCode": r.PathValue("code")}))
	}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	tools := func(key string) string {
		t.Helper()
		request, err := http.NewRequest(http.MethodPost, server.URL+"/mcp?codemode=false",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", "2025-11-25")
		request.Header.Set("X-API-Key", key)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, 200, response.StatusCode)
		var value struct {
			Result struct {
				Tools []struct{ Name string } `json:"tools"`
			} `json:"result"`
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&value))
		var names []string
		for _, tool := range value.Result.Tools {
			names = append(names, tool.Name)
		}
		return strings.Join(names, "\n")
	}
	require.Contains(t, tools(reader), "uns_metadata_find")
	require.NotContains(t, tools(writer), "uns_metadata_insert_one")
	require.Contains(t, tools(manager), "uns_metadata_insert_one")
	call := func(key, code, idempotency string, status int) object {
		t.Helper()
		raw, err := json.Marshal(object{"input": object{"value": idempotency}, "idempotencyKey": idempotency})
		require.NoError(t, err)
		request, err := http.NewRequest(http.MethodPost, server.URL+"/openapi/v2/stream-requests/"+code+"/invoke", bytes.NewReader(raw))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-API-Key", key)
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		var value object
		require.NoError(t, json.NewDecoder(response.Body).Decode(&value))
		require.Equal(t, status, response.StatusCode, "%v", value)
		return value
	}
	require.EqualValues(t, 2, call(reader, "authority.read", "read-once", 200)["result"].(object)["page"])
	require.EqualValues(t, 2, pages.Load())
	call(reader, "authority.write", "denied", 403)
	first := call(writer, "authority.write", "write-once", 200)
	replayed := call(writer, "authority.write", "write-once", 200)
	require.Equal(t, first["runID"], replayed["runID"])
	require.Equal(t, true, replayed["replayed"])
	require.Len(t, a.post(reader, "records/find", object{"collectionId": "authority-data"}, 200)["items"], 1)

	// Keep the output frozen while the first commit fails, then revoke only
	// Request write. UNS write remains present so recovery must check the entry.
	db := a.svc.App.Store.UnsDB()
	require.NoError(t, db.Exec(`CREATE FUNCTION public.reject_authority_test_write() RETURNS trigger LANGUAGE plpgsql AS $$
	BEGIN IF NEW.id = 'recovery-denied' THEN RAISE EXCEPTION 'test commit unavailable'; END IF; RETURN NEW; END $$;
	CREATE TRIGGER reject_authority_test_write BEFORE INSERT OR UPDATE ON public.uns_record
	FOR EACH ROW EXECUTE FUNCTION public.reject_authority_test_write()`).Error)
	call(writer, "authority.write", "recovery-denied", 500)
	runs, _, err := repo.NewSourceStreamRepo(ctx).Runs(ctx, repo.StreamRunFilter{StreamID: stream["id"].(int64)})
	require.NoError(t, err)
	var recoveryID string
	for _, run := range runs {
		if run.Status == "partial-failure" {
			recoveryID = run.ID
		}
	}
	require.NotEmpty(t, recoveryID)
	_, err = keys.UpdateAPIKey(ctx, writerRow.ID, 0, writerRow.Name, "data_writer", []string{"uns.read", "uns.write", "stream.requests.invoke"})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`DROP TRIGGER reject_authority_test_write ON public.uns_record;
	DROP FUNCTION public.reject_authority_test_write()`).Error)
	require.Eventually(t, func() bool {
		var state string
		return db.Table("public.uns_stream_run_owner").Where("run_id = ?", recoveryID).Pluck("recovery_state", &state).Error == nil && state == "quarantined"
	}, 15*time.Second, 100*time.Millisecond)
	require.Empty(t, a.post(reader, "records/find", object{"collectionId": "authority-data", "filter": object{"_id": "recovery-denied"}}, 200)["items"])
	receiptRow, receiptKey, err := keys.CreateAPIKey(ctx, "receipt-reader", 0, 1, "full_access", "internal", "service", []string{"stream.requests.invoke", "control.read"})
	require.NoError(t, err)
	called := call(receiptKey, "authority.read", "receipt", 200)
	_, err = keys.UpdateAPIKey(ctx, receiptRow.ID, 0, receiptRow.Name, "full_access", []string{"control.read"})
	require.NoError(t, err)
	call(receiptKey, "authority.read", "receipt", 403)
	request, err := http.NewRequest(http.MethodPost, server.URL+"/openapi/v1/controls/authority.read/invocations/get",
		strings.NewReader(`{"idempotencyKey":"receipt"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-API-Key", receiptKey)
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, 200, response.StatusCode)
	var receipt object
	require.NoError(t, json.NewDecoder(response.Body).Decode(&receipt))
	require.Equal(t, called["runID"], receipt["data"].(object)["execution"].(object)["runId"])
	require.EqualValues(t, 4, pages.Load(), "读取回执不会重新发出 HTTP 请求")
	_, err = keys.UpdateAPIKey(ctx, writerRow.ID, 0, writerRow.Name, "data_writer", []string{"stream.requests.invoke"})
	require.NoError(t, err)
	call(writer, "authority.write", "write-once", 403)
	call(writer, "authority.write", "new-denied", 403)
	require.NoError(t, keys.DeleteAPIKey(ctx, writerRow.ID, 0))
	call(writer, "authority.read", "after-revoke", 401)
}
