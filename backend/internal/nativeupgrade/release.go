package nativeupgrade

import (
	"backend/internal/nativedesktop"
	"backend/internal/runtimeenv"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const (
	ossPrefix      = "https://tier0-edge-download.oss-cn-hangzhou.aliyuncs.com/edge/"
	maxPackageSize = 2 << 30
	sourceTimeout  = 8 * time.Second
	downloadWindow = 15 * time.Second
	downloadBatch  = 1 << 20
)

type Release struct {
	Version        string `json:"version"`
	Revision       uint32 `json:"revision"`
	Source         string `json:"source"`
	Asset          string `json:"asset"`
	URL            string `json:"url"`
	Digest         string `json:"digest"`
	Size           int64  `json:"size"`
	SourceRevision string `json:"sourceRevision,omitempty"`
}

type releaseManifest struct {
	Tag            string `json:"tag_name"`
	Revision       uint32 `json:"revision"`
	SourceRevision string `json:"source_commit"`
	Assets         []struct {
		Name           string  `json:"name"`
		URL            string  `json:"browser_download_url"`
		Digest         string  `json:"digest"`
		Size           int64   `json:"size"`
		Revision       *uint32 `json:"revision"`
		SourceRevision string  `json:"source_commit"`
	} `json:"assets"`
}

var errReleaseNotFound = errors.New("update request returned HTTP 404")

func Latest(ctx context.Context) (*Release, error) {
	id := runtimeenv.Identity()
	if id.Edition != "edge" || id.Deployment != "native" {
		return nil, nil
	}
	name := map[string]string{
		"windows/amd64": "Tier0-Edge-Windows-x64-Setup.exe",
		"darwin/arm64":  "Tier0-Edge-macOS-arm64.dmg",
		"darwin/amd64":  "Tier0-Edge-macOS-amd64.dmg",
		"linux/amd64":   "Tier0-Edge-linux-amd64.run",
		"linux/arm64":   "Tier0-Edge-linux-arm64.run",
	}[id.Platform]
	if name == "" {
		return nil, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "package.json"))
	if err != nil {
		return nil, err
	}
	var installed struct {
		ProductVersion string `json:"productVersion"`
		Revision       uint32 `json:"revision"`
	}
	if err = json.Unmarshal(raw, &installed); err != nil {
		return nil, err
	}
	if installed.ProductVersion != runtimeenv.BuildVersion {
		return nil, errors.New("installed package version does not match the launcher")
	}
	site, err := nativedesktop.SiteFromManifest(raw)
	if err != nil {
		return nil, err
	}
	profile, ok := nativedesktop.LookupSiteProfile(site)
	if !ok {
		return nil, fmt.Errorf("unknown native Edge site profile %q", site)
	}
	return latestRelease(ctx, profile, name, installed.ProductVersion, installed.Revision, false)
}

func latestRelease(ctx context.Context, profile nativedesktop.SiteProfile, name, version string, revision uint32, allowSameRevision bool) (*Release, error) {
	ctx, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	prefix := ossPrefix + profile.UpdatePath + "/"
	manifest := name + ".release.json"
	res, err := request(ctx, http.MethodGet, prefix+"latest/"+manifest)
	if errors.Is(err, errReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s release: %w", profile.UpdatePath, err)
	}
	defer res.Body.Close()
	return releaseFromManifest(res.Body, profile, name, version, revision, allowSameRevision)
}

func releaseFromManifest(body io.Reader, profile nativedesktop.SiteProfile, name, installedVersion string, installedRevision uint32, allowSameRevision bool) (*Release, error) {
	var latest releaseManifest
	if err := json.NewDecoder(io.LimitReader(body, 2<<20)).Decode(&latest); err != nil {
		return nil, err
	}
	version := runtimeenv.NativeBaseVersion(strings.TrimPrefix(latest.Tag, "v"))
	if latest.Tag != "v"+version {
		return nil, errors.New("invalid tag for a versioned release manifest")
	}
	if _, err := runtimeenv.CompareNativeVersions(version, latest.Revision, installedVersion, installedRevision); err != nil {
		return nil, err
	}
	for _, a := range latest.Assets {
		if a.Name != name {
			continue
		}
		revision := latest.Revision
		if a.Revision != nil {
			if *a.Revision != latest.Revision {
				return nil, errors.New("package revision does not match its batch")
			}
			revision = *a.Revision
		}
		order, err := runtimeenv.CompareNativeVersions(version, revision, installedVersion, installedRevision)
		if err != nil || order < 0 || (order == 0 && !allowSameRevision) {
			return nil, err
		}
		assetPath := fmt.Sprintf("%s-revision-%d-%s", latest.Tag, revision, name)
		address := ossPrefix + profile.UpdatePath + "/" + assetPath
		hash, err := hex.DecodeString(strings.TrimPrefix(a.Digest, "sha256:"))
		if a.URL != address || !strings.HasPrefix(a.Digest, "sha256:") || err != nil || len(hash) != sha256.Size || a.Size <= 0 || a.Size > maxPackageSize {
			return nil, errors.New("invalid release asset metadata")
		}
		sourceRevision := a.SourceRevision
		if sourceRevision == "" {
			sourceRevision = latest.SourceRevision
		}
		return &Release{Version: version, Revision: revision, Source: profile.UpdatePath, Asset: name,
			URL: address, Digest: hex.EncodeToString(hash), Size: a.Size, SourceRevision: sourceRevision}, nil
	}
	return nil, nil
}

func ReportAvailable(ctx context.Context, out io.Writer) {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	var last Release
	for {
		if r, err := Latest(ctx); err == nil && r != nil && (r.Version != last.Version || r.Revision != last.Revision || r.Source != last.Source) {
			fmt.Fprintf(out, "Tier0 Edge v%s revision %d is available from %s: %s (run tier0 upgrade)\n", r.Version, r.Revision, r.Source, r.URL)
			last = *r
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

var client = newHTTPClient()

func newHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = sourceTimeout
	return &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		host := req.URL.Hostname()
		if len(via) >= 5 || req.URL.Scheme != "https" || host != via[0].URL.Hostname() {
			return errors.New("unexpected release download redirect")
		}
		return nil
	}}
}

func request(ctx context.Context, method, address string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	res, err := client.Do(req)
	if err != nil {
		var requestError *url.Error
		if errors.As(err, &requestError) {
			return nil, fmt.Errorf("update request failed: %w", requestError.Err)
		}
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		if res.StatusCode == http.StatusNotFound {
			return nil, errReleaseNotFound
		}
		return nil, fmt.Errorf("update request returned HTTP %d", res.StatusCode)
	}
	return res, nil
}

// Download writes into a private staging directory supplied by the caller.
func (r Release) Download(ctx context.Context, staging string, report func(DownloadProgress)) (string, error) {
	return r.download(ctx, staging, 250*time.Millisecond, report)
}

func (r Release) download(ctx context.Context, staging string, sampleEvery time.Duration, report func(DownloadProgress)) (string, error) {
	file := filepath.Join(staging, r.Asset)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			_ = f.Close()
			_ = os.Remove(file)
		}
	}()

	if err = r.downloadFrom(ctx, r.URL, f, downloadBatch, sampleEvery, report); err != nil {
		return "", fmt.Errorf("%s download: %w", r.Source, err)
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	complete = true
	return file, nil
}

type DownloadProgress struct {
	Bytes          int64
	TotalBytes     int64
	BytesPerSecond *int64
	Verifying      bool
}

type downloadProgressWriter struct {
	bytes           atomic.Int64
	window          *time.Timer
	batch           int64
	lastWindowBytes int64
}

func (w *downloadProgressWriter) Write(p []byte) (int, error) {
	bytes := w.bytes.Add(int64(len(p)))
	if bytes-w.lastWindowBytes >= w.batch {
		w.lastWindowBytes = bytes
		w.window.Reset(downloadWindow)
	}
	return len(p), nil
}

func (w *downloadProgressWriter) sample(total int64, interval time.Duration, report func(DownloadProgress)) func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		lastTime := time.Now()
		var lastBytes int64
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				now, bytes := time.Now(), w.bytes.Load()
				speed := int64(float64(bytes-lastBytes) / now.Sub(lastTime).Seconds())
				lastTime, lastBytes = now, bytes
				report(DownloadProgress{Bytes: bytes, TotalBytes: total, BytesPerSecond: &speed})
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

func (r Release) downloadFrom(ctx context.Context, address string, destination io.Writer, batch int64, sampleEvery time.Duration, report func(DownloadProgress)) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	ctx, cancelAttempt := context.WithCancelCause(ctx)
	defer cancelAttempt(nil)
	if report != nil {
		report(DownloadProgress{TotalBytes: r.Size})
	}
	header := time.AfterFunc(sourceTimeout, func() { cancelAttempt(errors.New("update server did not respond in time")) })
	res, err := request(ctx, http.MethodGet, address)
	header.Stop()
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
	defer res.Body.Close()
	hash := sha256.New()
	window := time.AfterFunc(downloadWindow, func() { cancelAttempt(errors.New("update download made too little progress")) })
	defer window.Stop()
	progress := &downloadProgressWriter{window: window, batch: batch}
	var stopSampling func()
	if report != nil {
		stopSampling = progress.sample(r.Size, sampleEvery, report)
	}
	n, err := io.Copy(io.MultiWriter(destination, hash, progress), io.LimitReader(res.Body, r.Size+1))
	if stopSampling != nil {
		stopSampling()
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}
	if report != nil {
		report(DownloadProgress{Bytes: n, TotalBytes: r.Size, Verifying: true})
	}
	if n != r.Size || hex.EncodeToString(hash.Sum(nil)) != r.Digest {
		return errors.New("download size or SHA-256 does not match release metadata")
	}
	return nil
}
