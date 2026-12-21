package k3sruntime

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"backend/internal/fleetprotocol"
)

const (
	credentialsPath   = "/var/run/secrets/tier0-fleet-runtime/"
	managedLabel      = "app.kubernetes.io/managed-by"
	installationLabel = "tier0.dev/installation-id"
	hiddenLabel       = "com.tier0.fleet.hidden"
	restartAnnotation = "tier0.dev/fleet-restart"
	maxObjectBytes    = 4 << 20
)

var (
	ErrUnsupported      = errors.New(fleetprotocol.ErrorCodeK3sRuntimeUnsupported)
	ErrUnavailable      = errors.New(fleetprotocol.ErrorCodeK3sRuntimeUnavailable)
	ErrNotFound         = errors.New("FLEET_CONTAINER_NOT_FOUND")
	ErrForbidden        = errors.New("FLEET_CONTAINER_RESTART_FORBIDDEN")
	ErrConflict         = errors.New("FLEET_CONTAINER_OPERATION_CONFLICT")
	ErrLogsUnavailable  = errors.New("FLEET_CONTAINER_LOGS_UNAVAILABLE")
	ErrOperationTimeout = errors.New("FLEET_OPERATION_TIMEOUT")
	objectName          = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	installationID      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type client struct {
	origin                  url.URL
	http                    *http.Client
	namespace, installation string
}

func newClient() (*client, error) {
	namespaceRaw, err := os.ReadFile(credentialsPath + "namespace")
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	namespace := strings.TrimSpace(string(namespaceRaw))
	installation := strings.TrimSpace(os.Getenv("TIER0_INSTALLATION_ID"))
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	portNumber, portErr := strconv.Atoi(port)
	if !objectName.MatchString(namespace) || !installationID.MatchString(installation) ||
		net.ParseIP(host) == nil || portErr != nil || portNumber < 1 || portNumber > 65535 {
		return nil, ErrUnavailable
	}
	ca, err := os.ReadFile(credentialsPath + "ca.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, ErrUnavailable
	}
	return &client{
		origin: url.URL{Scheme: "https", Host: net.JoinHostPort(host, port)},
		http: &http.Client{
			Timeout:       10 * time.Second,
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		namespace:    namespace,
		installation: installation,
	}, nil
}

func (c *client) corePath(resource string) string {
	return "/api/v1/namespaces/" + c.namespace + "/" + resource
}

func (c *client) appsPath(resource string) string {
	return "/apis/apps/v1/namespaces/" + c.namespace + "/" + resource
}

func (c *client) request(ctx context.Context, method, path string, query url.Values, patch []byte) (*http.Response, error) {
	// Kubernetes rotates the projected token. Resolve it for every request.
	raw, err := os.ReadFile(credentialsPath + "token")
	token := strings.TrimSpace(string(raw))
	if err != nil || token == "" {
		return nil, ErrUnavailable
	}
	endpoint := c.origin
	endpoint.Path, endpoint.RawQuery = path, query.Encode()
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(patch))
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	}
	response, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return response, nil
	}
	response.Body.Close()
	switch response.StatusCode {
	case http.StatusNotFound:
		return nil, ErrNotFound
	case http.StatusConflict:
		return nil, ErrConflict
	default:
		return nil, ErrUnavailable
	}
}

func (c *client) get(ctx context.Context, path string, query url.Values, target any) error {
	response, err := c.request(ctx, http.MethodGet, path, query, nil)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxObjectBytes+1))
	if err != nil || len(raw) > maxObjectBytes || json.Unmarshal(raw, target) != nil {
		return ErrUnavailable
	}
	return nil
}

type objectList[T any] struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []T `json:"items"`
}

func listOwned[T any](ctx context.Context, c *client, path string) ([]T, error) {
	query := url.Values{
		"labelSelector": {managedLabel + "=tier0-k3s," + installationLabel + "=" + c.installation},
		"limit":         {"100"},
	}
	var items []T
	for page := 0; page < 10; page++ {
		var response objectList[T]
		if err := c.get(ctx, path, query, &response); err != nil {
			return nil, ErrUnavailable
		}
		items = append(items, response.Items...)
		if response.Metadata.Continue == "" {
			return items, nil
		}
		query.Set("continue", response.Metadata.Continue)
	}
	return nil, ErrUnavailable
}
