package appgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"backend/internal/config"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeRouteSocketIdentity(t *testing.T) {
	id, other := uuid.NewString(), uuid.NewString()
	g := &Gateway{conf: config.AppGatewayConfig{PortRangeStart: 32000, PortRangeEnd: 32019}, router: NewRouter()}
	g.router.AddRoute(&repo.AppGatewayRoute{OwnerKind: "native", AppID: id, AccessMode: "port", Port: 32000})
	g.router.AddRoute(&repo.AppGatewayRoute{OwnerKind: "native", AppID: other, AccessMode: "subdomain", Domain: "other.example.test"})
	request := httptest.NewRequest("GET", "http://localhost:32000/", nil)
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 32000}))
	require.Equal(t, id, g.resolveRoute(request).AppID)
	request.Host = "localhost:32001"
	require.Nil(t, g.resolveRoute(request))
	request.Host = "other.example.test:32000"
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8080}))
	require.Equal(t, other, g.resolveRoute(request).AppID)
	request.Host = "unknown.example.test:32000"
	require.Nil(t, g.resolveRoute(request))
}

func TestNativeGatewayRouteTransactionAndOwnership(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	legacy := repo.AppGatewayRoute{AppID: uuid.NewString(), OwnerKind: "project", AccessMode: "subdomain", Domain: "legacy.example.test", ContainerPort: 8080}
	routes := repo.NewAppGatewayRouteRepo(store)
	require.NoError(t, routes.Insert(ctx, &legacy))
	installations := repo.NewAppInstallationRepo(store)
	id := uuid.NewString()
	row, err := installations.Begin(ctx, id, "test-operation")
	require.NoError(t, err)
	manifest := json.RawMessage(`{"configurationRef":"test-only"}`)
	conflicting := []repo.AppGatewayRoute{{OwnerKind: "native", AppID: id, AccessMode: "subdomain", Domain: "LEGACY.example.test"}}
	require.Error(t, installations.Commit(ctx, id, "test-operation", row.Revision, "release", manifest, "digest", "App", "1", conflicting))
	unchanged, err := installations.Get(ctx, id)
	require.NoError(t, err)
	require.Empty(t, unchanged.ReleaseID)
	require.Equal(t, int64(0), unchanged.Revision)
	rows, err := routes.ListNative(ctx, id)
	require.NoError(t, err)
	require.Empty(t, rows)
	native := []repo.AppGatewayRoute{{OwnerKind: "native", AppID: id, AccessMode: "subdomain", Domain: "a.example.test"}, {OwnerKind: "native", AppID: id, AccessMode: "subdomain", Domain: "b.example.test"}}
	require.NoError(t, installations.Commit(ctx, id, "test-operation", row.Revision, "release", manifest, "digest", "App", "1", native))
	rows, err = routes.ListNative(ctx, id)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.NoError(t, routes.DeleteByAppID(ctx, id))
	rows, err = routes.ListNative(ctx, id)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	_, err = routes.FindByAppID(ctx, id)
	require.ErrorIs(t, err, repo.ErrNotFound)
	require.NoError(t, installations.Uninstall(ctx, id))
	rows, err = routes.ListNative(ctx, id)
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = routes.FindByAppID(ctx, legacy.AppID)
	require.NoError(t, err)
}

func TestNativeGatewayReservationLifecycle(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := probe.Addr().(*net.TCPAddr).Port
	probe.Close()
	g := &Gateway{conf: config.AppGatewayConfig{Enabled: true, PortRangeStart: port, PortRangeEnd: port, ListenerScheme: "http", ExternalHost: "portal.example.test"}, router: NewRouter(), listeners: map[int]net.Listener{}, nativeHandler: func(w http.ResponseWriter, r *http.Request, id string) {
		w.Header().Set("Test-App", id)
		w.WriteHeader(204)
	}}
	t.Cleanup(func() { g.stopListener(port) })
	id := uuid.NewString()
	held, err := g.PrepareNative(ctx, id, "port", port, nil)
	require.NoError(t, err)
	other, err := g.PrepareNative(ctx, uuid.NewString(), "port", port, nil)
	require.Error(t, err)
	require.Nil(t, other)
	held.Abort()
	held.Abort()
	reservation, err := g.PrepareNative(ctx, id, "port", 0, nil)
	require.NoError(t, err)
	defer reservation.Abort()
	require.Equal(t, port, reservation.Port)
	installations := repo.NewAppInstallationRepo(store)
	row, err := installations.Begin(ctx, id, "install")
	require.NoError(t, err)
	require.NoError(t, installations.Commit(ctx, id, "install", row.Revision, "release", json.RawMessage(`{}`), "digest", "App", "1", reservation.Routes))
	reservation.Publish()
	client := &http.Client{Timeout: 2 * time.Second}
	visit := func() {
		response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
		require.NoError(t, err)
		response.Body.Close()
		require.Equal(t, 204, response.StatusCode)
		require.Equal(t, id, response.Header.Get("Test-App"))
	}
	visit()
	replacement, err := g.PrepareNative(ctx, id, "port", port, nil)
	require.NoError(t, err)
	replacement.Abort()
	visit()
	_, err = g.PrepareNative(ctx, uuid.NewString(), "subdomain", 0, []string{"portal.example.test"})
	require.Error(t, err)
	domain, err := g.PrepareNative(ctx, id, "subdomain", 0, []string{"one.example.test", "two.example.test"})
	require.NoError(t, err)
	defer domain.Abort()
	current, err := installations.Get(ctx, id)
	require.NoError(t, err)
	require.NoError(t, installations.ReconcileNativeAccess(ctx, id, current.Revision, json.RawMessage(`{}`), domain.Routes))
	domain.Publish()
	require.Equal(t, id, g.router.FindByDomain("one.example.test").AppID)
	require.Equal(t, id, g.router.FindByDomain("two.example.test").AppID)
	require.Nil(t, g.router.FindByPort(port))
	released, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	require.NoError(t, err)
	released.Close()
	_, err = g.PrepareNative(ctx, uuid.NewString(), "subdomain", 0, []string{"two.example.test"})
	require.Error(t, err)
}

func TestNativeGatewayRejectsPortModeWhenDisabled(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	disabled := false
	g := NewGatewayInstance(config.Config{AppGateway: config.AppGatewayConfig{
		Enabled:           true,
		DefaultAccessMode: "path",
		PortModeEnabled:   &disabled,
		ExternalHost:      "192.0.2.24",
		ExternalPort:      18443,
		Scheme:            "https",
	}})
	g.BindNativeHandler(func(http.ResponseWriter, *http.Request, string) {})
	require.False(t, g.PortModeEnabled())

	id := uuid.NewString()
	_, err := g.PrepareNative(ctx, id, "port", 0, nil)
	require.ErrorContains(t, err, "dedicated port access mode is disabled")

	pathRes, err := g.PrepareNative(ctx, id, "path", 0, nil)
	require.NoError(t, err)
	require.NotNil(t, pathRes)
	pathRes.Abort()

	subRes, err := g.PrepareNative(ctx, id, "subdomain", 0, []string{"app.example.test"})
	require.NoError(t, err)
	require.NotNil(t, subRes)
	subRes.Abort()
}
