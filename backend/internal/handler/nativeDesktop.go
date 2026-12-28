package handler

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	"backend/internal/httpx"
	"backend/internal/nativedesktop"
	"backend/internal/runtimeenv"
	"backend/internal/svc"

	"github.com/zeromicro/go-zero/rest"
)

const nativeOpenTTL = 30 * time.Second

type nativeTicket struct {
	value   string
	expires time.Time
}

func (t nativeTicket) matches(value string) bool {
	return time.Now().Before(t.expires) && subtle.ConstantTimeCompare([]byte(t.value), []byte(value)) == 1
}

type nativeDesktop struct {
	ctx                  *svc.ServiceContext
	secret, host, origin string
	site                 nativedesktop.SiteProfile
	mu                   sync.Mutex
	open                 nativeTicket
	password             nativeTicket
	fleetMu              sync.Mutex
	device               *nativeDevice
}

// RegisterNativeDesktopHandlers is called only for the primary loopback
// listener. These routes use a private launcher secret or a one-use browser
// proof, independently of normal LAN sessions and application permissions.
func RegisterNativeDesktopHandlers(server *rest.Server, ctx *svc.ServiceContext, port int) {
	secret := os.Getenv(nativedesktop.SecretEnv)
	if !runtimeenv.IsNative() || !runtimeenv.IsEdge() || len(secret) < 32 {
		return
	}
	site := os.Getenv(nativedesktop.SiteProfileEnv)
	if site == "" {
		site = nativedesktop.DefaultSiteProfile
	}
	if _, ok := nativedesktop.LookupSiteProfile(site); !ok && nativedesktop.ExecutableSite() != site {
		return
	}
	profile, _ := nativedesktop.LookupSiteProfile(site)
	host := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	d := &nativeDesktop{ctx: ctx, secret: secret, host: host, origin: "http://" + host, site: profile}
	routes := []rest.Route{
		{Method: http.MethodPost, Path: nativedesktop.ActionPath, Handler: d.local(d.action)},
	}
	if runtime.GOOS != "linux" {
		routes = append(routes,
			rest.Route{Method: http.MethodGet, Path: nativedesktop.OpenPath, Handler: d.local(d.openPlatform)},
			rest.Route{Method: http.MethodGet, Path: nativedesktop.AccessPasswordPath, Handler: d.local(d.passwordPage)},
			rest.Route{Method: http.MethodPost, Path: nativedesktop.AccessPasswordPath, Handler: d.local(d.setPassword)},
		)
	}
	server.AddRoutes(routes, rest.WithTimeout(40*time.Second))
}

func (d *nativeDesktop) local(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		remote, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || remote != "127.0.0.1" || r.Host != d.host {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		if d.ctx.App.Audit != nil {
			d.ctx.App.Audit.Suppress(r.Context())
		}
		next(w, r)
	}
}

func nativeRandom() string {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func (d *nativeDesktop) action(w http.ResponseWriter, r *http.Request) {
	d.actionForOS(w, r, runtime.GOOS)
}

func (d *nativeDesktop) actionForOS(w http.ResponseWriter, r *http.Request, platform string) {
	if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+d.secret)) != 1 {
		http.Error(w, "Desktop authorization required", http.StatusForbidden)
		return
	}
	var result nativedesktop.Result
	action := r.URL.Query().Get("action")
	if platform == "linux" && action != nativedesktop.DeviceStart && action != nativedesktop.DeviceStatus && action != "disconnect" {
		http.NotFound(w, r)
		return
	}
	switch action {
	case nativedesktop.DeviceStart, "connect":
		result = d.startDevice(r.Context(), false)
	case nativedesktop.DeviceReauthorize:
		result = d.startDevice(r.Context(), true)
	case nativedesktop.DeviceStatus, "status":
		result = d.deviceStatus(r.Context())
	case "platform":
		ticket := nativeRandom()
		d.mu.Lock()
		d.open = nativeTicket{ticket, time.Now().Add(nativeOpenTTL)}
		d.mu.Unlock()
		result.URL = d.origin + nativedesktop.OpenPath + "?ticket=" + ticket
	case "access-password":
		// Separate from the platform sign-in ticket. The fragment never enters an HTTP URL.
		ticket := nativeRandom()
		d.mu.Lock()
		d.password = nativeTicket{ticket, time.Now().Add(5 * time.Minute)}
		d.mu.Unlock()
		result.URL = d.origin + nativedesktop.AccessPasswordPath + "#" + ticket
	case "disconnect":
		d.fleetMu.Lock()
		defer d.fleetMu.Unlock()
		d.mu.Lock()
		device := d.device
		d.device = nil
		d.mu.Unlock()
		if device != nil {
			device.cancel()
			go d.reportDeviceResult(device, "failed")
		}
		if _, err := d.ctx.App.Cluster.DisconnectCurrentConnection(r.Context()); err != nil {
			http.Error(w, "Could not disconnect from the center", http.StatusServiceUnavailable)
			return
		}
	default:
		http.Error(w, "Unknown desktop action", http.StatusBadRequest)
		return
	}
	statusAction := action == "status" || action == nativedesktop.DeviceStatus
	if statusAction || result.Configured {
		workspace, center, nodeID := d.ctx.App.Cluster.NativeDesktopWorkspace()
		if workspace.ID != "" && d.site.MatchesCenter(center) {
			result.WorkspaceName = workspace.Name
			result.NodeID = nodeID
			result.NodeName = workspace.NodeName
			if result.WorkspaceName == "" {
				result.WorkspaceName = workspace.ID
			}
			fleetPath := d.site.CloudOrigin + "/ws/" + url.PathEscape(workspace.ID) + "/streams"
			result.WorkspaceURL = fleetPath + "?tab=fleet"
			if nodeID != "" {
				query := url.Values{"tab": {"fleet"}, "fleetNode": {nodeID}}
				result.FleetNodeURL = fleetPath + "?" + query.Encode()
			}
		}
		if statusAction && result.Configured {
			sync := d.ctx.App.Cluster.NativeSyncStatus(r.Context())
			result.Sync = &sync
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

func (d *nativeDesktop) openPlatform(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	valid := d.open.matches(r.URL.Query().Get("ticket"))
	if valid {
		d.open = nativeTicket{}
	}
	d.mu.Unlock()
	if !valid {
		http.Error(w, "Open the platform again from the Tier0 Edge menu.", http.StatusForbidden)
		return
	}
	d.login(w, r, "/")
}

func (d *nativeDesktop) login(w http.ResponseWriter, r *http.Request, location string) {
	login, err := d.ctx.App.Auth.LoginNativeAdmin(r.Context())
	if err != nil {
		http.Error(w, "The local administrator account is unavailable.", http.StatusServiceUnavailable)
		return
	}
	expires, _ := time.Parse(time.RFC3339, login.SessionExpireAt)
	httpx.SetBrowserSession(w, login.Token, expires, httpx.BrowserSessionSecure(r, d.ctx.Config.AppGateway.Scheme))
	http.Redirect(w, r, location, http.StatusSeeOther)
}
