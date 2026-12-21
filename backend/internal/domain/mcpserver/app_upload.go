package mcpserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/appinstall"
	"backend/internal/domain/asset"
	"backend/internal/domain/audit"
	"backend/internal/mcpaccess"
)

const AppUploadPath = "/mcp/app-upload"
const maxInlineZIP = 8 << 20
const maxAppUploads = 64
const maxUploadsPerGrant = 16

type appTools struct {
	manager *appinstall.MCP
	files   *asset.Service
	audit   *audit.Service
	refresh func(context.Context, contextx.Subject) (contextx.Subject, error)
	mu      sync.Mutex
	uploads map[string]*appUpload
	slots   chan struct{}
}

// Uploads belong to one OAuth grant. Only the digest of the one-use transport
// secret is retained. Neither this secret nor an asset ID authorizes execution.
type appUpload struct {
	userID          int64
	grantID, digest string
	scopes          []string
	size            int64
	expires         time.Time
	claimed         bool
	fileID          string
}

func (s *Service) SetNativeApps(manager *appinstall.Management, files *asset.Service, log *audit.Service, refresh func(context.Context, contextx.Subject) (contextx.Subject, error)) {
	if manager == nil || files == nil || refresh == nil {
		return
	}
	s.apps = &appTools{manager: appinstall.NewMCP(manager, refresh), files: files, audit: log, refresh: refresh, uploads: make(map[string]*appUpload), slots: make(chan struct{}, 4)}
}

type appUploadInput struct {
	SHA256    string `json:"sha256" jsonschema:"Lowercase SHA-256 of the exact ZIP bytes"`
	SizeBytes int64  `json:"sizeBytes" jsonschema:"Exact length of the ZIP in bytes"`
	ZIPBase64 string `json:"zipBase64,omitempty" jsonschema:"Optional standard base64 for small packages up to 8 MiB. Omit for a one-use upload ticket."`
}

func uploadID(ticket string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(ticket))) }

func (a *appTools) prepare(ctx context.Context, subject contextx.Subject, in appUploadInput) (map[string]any, error) {
	if in.SizeBytes <= 0 || in.SizeBytes > appinstall.MaxBundleBytes || len(in.SHA256) != 64 || strings.Trim(in.SHA256, "0123456789abcdef") != "" {
		return nil, appFault("INVALID_PACKAGE", "Provide the ZIP byte length (up to 512 MiB) and lowercase SHA-256.")
	}
	var inline []byte
	if in.ZIPBase64 != "" {
		if in.SizeBytes > maxInlineZIP || len(in.ZIPBase64) != base64.StdEncoding.EncodedLen(int(in.SizeBytes)) {
			return nil, appFault("INVALID_PACKAGE", "Inline package size mismatch or exceeds 8 MiB. Omit zipBase64 for a ticket.")
		}
		var err error
		inline, err = base64.StdEncoding.Strict().DecodeString(in.ZIPBase64)
		if err != nil || int64(len(inline)) != in.SizeBytes {
			return nil, appFault("INVALID_PACKAGE", "Invalid base64 or byte length.")
		}
	}
	var secret [32]byte
	rand.Read(secret[:])
	ticket := "mcap_" + hex.EncodeToString(secret[:])
	id := uploadID(ticket)
	now := time.Now()
	entry := &appUpload{userID: subject.UserID, grantID: subject.MCPGrantID, scopes: append([]string(nil), subject.MCPScopes...), digest: in.SHA256, size: in.SizeBytes, expires: now.Add(5 * time.Minute)}
	a.mu.Lock()
	active := 0
	for k, v := range a.uploads {
		if !now.Before(v.expires) {
			delete(a.uploads, k)
			continue
		}
		if v.grantID == subject.MCPGrantID {
			active++
		}
	}
	if len(a.uploads) >= maxAppUploads || active >= maxUploadsPerGrant {
		a.mu.Unlock()
		return nil, appFault("UPLOAD_BUSY", "Too many active uploads. Retry later.")
	}
	a.uploads[id] = entry
	a.mu.Unlock()
	response := map[string]any{"uploadId": id, "sha256": in.SHA256, "sizeBytes": in.SizeBytes, "expiresAt": entry.expires.UnixMilli()}
	if inline != nil {
		if code := a.receive(ctx, ticket, in.SizeBytes, bytes.NewReader(inline)); code != http.StatusNoContent {
			return nil, uploadError(code)
		}
		response["uploaded"] = true
		response["expiresAt"] = entry.expires.UnixMilli()
	} else {
		response["uploaded"] = false
		response["uploadPath"] = AppUploadPath
		response["ticket"] = ticket
	}
	return response, nil
}

func uploadError(code int) error {
	switch code {
	case http.StatusForbidden, http.StatusUnauthorized:
		return appFault("FORBIDDEN", "Upload expired or deployment grant is no longer valid.")
	case http.StatusUnprocessableEntity:
		return appFault("INVALID_PACKAGE", "ZIP digest, length or package layout mismatch.")
	case http.StatusTooManyRequests:
		return appFault("UPLOAD_BUSY", "Too many concurrent uploads.")
	default:
		return appFault("UPLOAD_FAILED", "Cannot store the App ZIP.")
	}
}

// Decisions are based on the TCP peer, never an address claimed by a proxy.
func localAppRequest(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	return err == nil && peer.Addr().Unmap().IsLoopback() && r.Header.Get("Forwarded") == "" && r.Header.Get("X-Forwarded-For") == "" && r.Header.Get("X-Real-IP") == ""
}

// ServeAppUpload transports bytes only. No file path, app selector, URL,
// browser session, OAuth bearer or general API key is accepted here.
func (s *Service) ServeAppUpload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.apps == nil || s.configuration.Disabled || !localAppRequest(r) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.Header.Get("Origin") != "" || r.Header.Get("Content-Encoding") != "" || r.Header.Get("Content-Type") != "application/zip" || r.ContentLength <= 0 || r.ContentLength > appinstall.MaxBundleBytes {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	value := r.Header.Get("Authorization")
	if len(r.Header.Values("Authorization")) != 1 || !strings.HasPrefix(value, "Bearer mcap_") || len(value) != len("Bearer mcap_")+64 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	body := http.MaxBytesReader(w, r.Body, r.ContentLength)
	w.WriteHeader(s.apps.receive(r.Context(), strings.TrimPrefix(value, "Bearer "), r.ContentLength, body))
}

func (a *appTools) receive(ctx context.Context, ticket string, size int64, body io.Reader) int {
	id := uploadID(ticket)
	a.mu.Lock()
	entry := a.uploads[id]
	if entry == nil || entry.claimed || !time.Now().Before(entry.expires) || entry.size != size {
		a.mu.Unlock()
		return http.StatusUnauthorized
	}
	select {
	case a.slots <- struct{}{}:
	default:
		a.mu.Unlock()
		return http.StatusTooManyRequests
	}
	entry.claimed = true
	a.mu.Unlock()
	defer func() {
		<-a.slots
		a.mu.Lock()
		if entry.fileID == "" {
			delete(a.uploads, id)
		}
		a.mu.Unlock()
	}()
	actor := contextx.Subject{AuthType: "mcpOAuth", UserID: entry.userID, MCPGrantID: entry.grantID, MCPRestricted: true, MCPScopes: entry.scopes}
	allowed := func() bool {
		live, err := a.refresh(ctx, actor)
		return err == nil && live.UserID == entry.userID && live.MCPGrantID == entry.grantID && mcpaccess.CanDeployApp(live)
	}
	if !allowed() {
		return http.StatusForbidden
	}
	// Validate the complete stream before persisting an asset. A truncated
	// client request or a wrong digest must leave no usable upload behind.
	file, err := os.CreateTemp("", "edge-app-*.zip")
	if err != nil {
		return http.StatusInternalServerError
	}
	defer os.Remove(file.Name())
	defer file.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, h), io.LimitReader(body, size+1))
	if err != nil || n != size || hex.EncodeToString(h.Sum(nil)) != entry.digest {
		return http.StatusUnprocessableEntity
	}
	if _, err = appinstall.InspectBundle(file.Name()); err != nil {
		return http.StatusUnprocessableEntity
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return http.StatusInternalServerError
	}
	if !allowed() || !time.Now().Before(entry.expires) {
		return http.StatusForbidden
	}
	saved, err := a.files.UploadContent(ctx, asset.UploadContentCommand{FileName: "app.zip", ContentType: "application/zip", Size: size, Reader: file, UserID: entry.userID})
	if err != nil || saved["fileId"] == nil {
		return http.StatusInternalServerError
	}
	a.mu.Lock()
	entry.fileID = fmt.Sprint(saved["fileId"])
	entry.expires = time.Now().Add(30 * time.Minute)
	a.mu.Unlock()
	return http.StatusNoContent
}

func (a *appTools) lookup(subject contextx.Subject, id string) (string, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry := a.uploads[id]
	if entry == nil || !time.Now().Before(entry.expires) || entry.userID != subject.UserID || entry.grantID != subject.MCPGrantID || entry.fileID == "" {
		return "", "", appFault("UPLOAD_NOT_FOUND", "Upload missing, unfinished or expired. Upload the ZIP again.")
	}
	return entry.fileID, entry.digest, nil
}
