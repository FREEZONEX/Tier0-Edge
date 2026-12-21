package bootstrap

import (
	"context"
	"net"
	"net/url"
	"os"
	"strings"

	"backend/internal/domain/lineage"
	"backend/internal/infra/outbox"
	"backend/internal/runtimeenv"
)

// The lineage export has its own outbox consumer: a slow or unreachable
// catalog only delays lineage events, never imports, sync or notifications.
func newLineageService(app *App) *lineage.Service {
	edition := runtimeenv.Edition()
	engine := "Tier0"
	if edition != "" {
		engine += " " + strings.ToUpper(edition[:1]) + edition[1:]
	}
	return lineage.New(lineage.NewHTTPDestination(), lineage.NewUNSPlanner(lineageInstanceName(app.Config.Cluster.ExternalHTTPBaseURL, app.Config.Cluster.NodeKey)),
		engine, app.Config.ProductVersion, lineage.WithTokenSecret([]byte(app.Config.Security.JwtSecret)))
}

// lineageInstanceName prefers the address an administrator configured for
// this instance. Without one the external URL falls back to a local IP that
// can change, so the persistent node key names the instance instead.
func lineageInstanceName(externalBaseURL, nodeKey string) string {
	for _, key := range []string{"CLUSTER_EXTERNAL_HTTP_BASE_URL", "ENTRANCE_URL", "APP_GATEWAY_LOGIN_URL", "ENTRANCE_DOMAIN", "APP_GATEWAY_EXTERNAL_HOST"} {
		if strings.TrimSpace(os.Getenv(key)) == "" {
			continue
		}
		parsed, err := url.Parse(externalBaseURL)
		if err != nil || parsed.Hostname() == "" {
			break
		}
		// A loopback or wildcard address names no particular instance.
		if ip := net.ParseIP(parsed.Hostname()); ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) || parsed.Hostname() == "localhost" {
			break
		}
		return parsed.Hostname()
	}
	return nodeKey
}

func newLineageOutboxWorker(app *App) *outbox.Worker {
	worker := outbox.NewWorker(context.Background(), outbox.WithBatchSize(4))
	if app != nil && app.Lineage != nil {
		worker.Register(lineage.DeliveryEventType, app.Lineage.Deliver)
	}
	return worker
}
