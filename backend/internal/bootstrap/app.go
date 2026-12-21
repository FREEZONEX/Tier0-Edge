package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"backend/internal/appgateway"
	"backend/internal/config"
	"backend/internal/contextx"
	"backend/internal/domain/aigateway"
	"backend/internal/domain/apikey"
	"backend/internal/domain/appinstall"
	"backend/internal/domain/asset"
	"backend/internal/domain/audit"
	"backend/internal/domain/auth"
	"backend/internal/domain/cluster"
	"backend/internal/domain/collectionalarm"
	"backend/internal/domain/collectionalarmcenter"
	"backend/internal/domain/connector"
	"backend/internal/domain/dataingest"
	"backend/internal/domain/dataquality"
	"backend/internal/domain/fleetapi"
	domaingateway "backend/internal/domain/gateway"
	"backend/internal/domain/home"
	"backend/internal/domain/iam"
	"backend/internal/domain/launchpad"
	"backend/internal/domain/lineage"
	"backend/internal/domain/loginlog"
	"backend/internal/domain/mcpoauth"
	"backend/internal/domain/mcpserver"
	"backend/internal/domain/mqtt"
	domainnotify "backend/internal/domain/notify"
	"backend/internal/domain/oauth"
	"backend/internal/domain/project"
	"backend/internal/domain/sourcestream"
	"backend/internal/domain/uns"
	"backend/internal/domain/unsmeta"
	"backend/internal/domain/unstemplate"
	"backend/internal/domain/unsv2"
	"backend/internal/gateway"
	"backend/internal/infra/cache"
	"backend/internal/infra/filestore"
	infrafleetagent "backend/internal/infra/fleetagent"
	"backend/internal/infra/k3sruntime"
	infraoutbox "backend/internal/infra/outbox"
	"backend/internal/infra/sourceprotocol"
	"backend/internal/infra/sourcestreamworker"
	"backend/internal/infra/streamexecutor"
	"backend/internal/permission"
	"backend/internal/product"
	"backend/internal/repo"
	"backend/internal/runtimeenv"
	"backend/internal/service/tenantpg"

	"github.com/zeromicro/go-zero/core/logx"
)

type App struct {
	LoginLog                *loginlog.Service
	closeOnce               sync.Once
	Config                  config.Config
	Store                   *repo.Store
	Cache                   *cache.Client
	NativeApps              *appinstall.Service
	NativeAppCredentials    *appinstall.Credentials
	NativeAppManagement     *appinstall.Management
	OIDC                    *auth.OIDCService
	Auth                    *auth.Service
	Audit                   *audit.Service
	APIKey                  *apikey.Service
	AIGateway               *aigateway.Service
	Asset                   *asset.Service
	Cluster                 *cluster.Service
	AlarmEdge               *collectionalarm.Service
	AlarmCenter             *collectionalarmcenter.Service
	stopCollectionAlarms    context.CancelFunc
	alarmCenterReady        atomic.Bool
	DataIngest              *dataingest.Service
	DataQuality             *dataquality.Service
	Home                    *home.Service
	IAM                     *iam.Service
	Launchpad               *launchpad.Service
	MQTT                    *mqtt.Service
	Notify                  *domainnotify.Service
	Connectors              *connector.Service
	OAuth                   *oauth.Service
	Project                 *project.Service
	UNS                     *uns.Service
	UnsMeta                 *unsmeta.Service
	UnsV2                   *unsv2.Service
	Unstemplate             *unstemplate.Service
	MCP                     *mcpserver.Service
	MCPOAuth                *mcpoauth.Service
	SourceStream            *sourcestream.Service
	ManagedMQTTEnabled      bool
	StreamExecutor          streamexecutor.Executor
	SourceModbus            *sourceprotocol.RemoteModbusDriver
	SourceStreamWorker      *sourcestreamworker.Worker
	Gateway                 *domaingateway.Service
	Permission              *permission.Evaluator
	HTTPGateway             *gateway.HTTPGateway
	AppGateway              *appgateway.Gateway
	OutboxWorker            *infraoutbox.Worker
	AuditOutboxWorker       *infraoutbox.Worker
	ConnectorWorker         *infraoutbox.Worker
	UnsPhysicalOutboxWorker *infraoutbox.Worker
	Lineage                 *lineage.Service
	LineageOutboxWorker     *infraoutbox.Worker
	TenantPGRegistry        *tenantpg.Registry
	TenantPGLifecycle       *tenantpg.Lifecycle
	StartedAt               time.Time
}

func newStreamExecutor(conf config.SourceStreamConf) (streamexecutor.Executor, error) {
	mode := conf.ResolvedExecutorMode()
	if runtimeenv.IsK3s() && (mode == "socket" || (mode == "local" && strings.TrimSpace(conf.ExecutorMode) == "")) {
		return nil, errors.New("containerized K3s requires explicit local mode or an HTTPS Stream executor")
	}
	switch mode {
	case "https":
		if !runtimeenv.IsK3s() {
			return nil, errors.New("HTTPS Stream executor is only supported by K3s")
		}
		serviceSlots := conf.ExecutorServiceSlots
		if serviceSlots <= 0 {
			serviceSlots = 1
		}
		return streamexecutor.NewHTTPSWithSlots(conf.ExecutorHTTPSURL, conf.ExecutorTLSCAFile, conf.ExecutorLocalToken, serviceSlots, conf.ExecutorTLSServer)
	case "local":
		return streamexecutor.NewLocal(conf.ExecutorBinary, conf.ExecutorSlots), nil
	case "socket":
		if strings.TrimSpace(conf.ExecutorEndpoints()) == "" {
			return nil, errors.New("socket Stream executor requires an endpoint")
		}
		return streamexecutor.New(conf.ExecutorEndpoints()), nil
	default:
		return nil, fmt.Errorf("STREAM_EXECUTOR_MODE must be local, socket or K3s https, got %q", conf.ExecutorMode)
	}
}

func New(ctx context.Context, c config.Config) (*App, error) {
	if strings.TrimSpace(c.Security.JwtSecret) == "" {
		return nil, errors.New("JWT_SECRET is required")
	}
	streamExecutor, executorErr := newStreamExecutor(c.SourceStream)
	if executorErr != nil {
		return nil, executorErr
	}
	fleetAgentClient := infrafleetagent.New(c.FleetAgent)
	if runtimeenv.IsK3s() {
		if !runtimeenv.SupportsK3sInstallation() {
			return nil, fmt.Errorf("unsupported K3s installation target: %s", runtimeenv.Identity().Platform)
		}
		if err := fleetAgentClient.ConfigurationError(); err != nil {
			return nil, fmt.Errorf("check K3s Fleet Agent protocol, local URL, token and HTTPS trust CA: %w", err)
		}
	}
	if c.Redis.Driver != "" && c.Redis.Driver != "memory" && c.Redis.Driver != "redis" {
		return nil, fmt.Errorf("unsupported cache driver: %s", c.Redis.Driver)
	}
	managedMQTT := c.ManagedMQTTEnabled()
	var broker config.MQTTEndpoint
	if managedMQTT {
		var err error
		broker, err = config.ParseMQTTEndpoint(c.DataIngest.MqttBrokers)
		if err != nil {
			return nil, fmt.Errorf("DATAINGEST_MQTT_BROKERS: %w", err)
		}
	} else {
		c.DisableManagedMQTT()
	}
	store, err := repo.Open(ctx, c.Database)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	if err := store.Migrate(ctx); err != nil {
		store.Close()
		return nil, fmt.Errorf("migrate db: %w", err)
	}
	if err := store.Seed(ctx, c.Security, c.Gateway); err != nil {
		store.Close()
		return nil, fmt.Errorf("seed db: %w", err)
	}
	cacheClient := cache.Open(c.Redis)
	app := &App{
		Config:             c,
		Store:              store,
		Cache:              cacheClient,
		Permission:         permission.New(ctx),
		StreamExecutor:     streamExecutor,
		StartedAt:          time.Now().UTC(),
		ManagedMQTTEnabled: managedMQTT,
	}
	app.Auth = auth.New(ctx, c.Security.JwtSecret)
	app.OIDC = auth.NewOIDCService(app.Auth, cacheClient, c.ExternalLoginEnabled(), config.ExternalSSOBaseURL(c.AppGateway))
	// This distribution does not initialize Vision, Anchor or AI Agent services.
	// Keep audit and core APIs independent of those optional runtimes.
	app.Audit = audit.New(ctx, audit.WithTrustProxyHeaders(c.Gateway.TrustProxyHeaders))
	app.LoginLog = loginlog.New(ctx)
	app.APIKey = apikey.New(ctx)
	app.Notify = domainnotify.New(ctx)
	app.Connectors = connector.New(store, c.SourceStream.CredentialKey)
	app.Asset, err = asset.New(ctx, asset.Config{
		Driver:        c.Storage.Driver,
		FileRoot:      c.Storage.FileRoot,
		PublicBaseURL: c.Storage.PublicBaseURL,
		S3: filestore.S3Config{
			Endpoint:         c.Storage.S3.Endpoint,
			Region:           c.Storage.S3.Region,
			Bucket:           c.Storage.S3.Bucket,
			PublicBucket:     c.Storage.S3.PublicBucket,
			AccessKeyID:      c.Storage.S3.AccessKeyID,
			SecretAccessKey:  c.Storage.S3.SecretAccessKey,
			SessionToken:     c.Storage.S3.SessionToken,
			UseSSL:           c.Storage.S3.UseSSL,
			PathStyle:        c.Storage.S3.PathStyle,
			PublicEndpoint:   c.Storage.S3.PublicEndpoint,
			BootstrapBuckets: c.Storage.S3.BootstrapBuckets,
		},
	})
	if err != nil {
		_ = cacheClient.Close()
		store.Close()
		return nil, fmt.Errorf("open filestore: %w", err)
	}
	app.DataIngest, err = dataingest.New(ctx, c.DataIngest, c.Database.SinkDbUrl, cacheClient)
	if err != nil {
		_ = cacheClient.Close()
		store.Close()
		return nil, fmt.Errorf("init dataingest: %w", err)
	}
	app.DataQuality, err = dataquality.New(ctx, c.DataQuality)
	if err != nil {
		app.DataIngest.Close()
		_ = cacheClient.Close()
		store.Close()
		return nil, fmt.Errorf("init data quality: %w", err)
	}
	if app.DataQuality.Enabled() {
		app.DataIngest.SetQualityObserver(app.DataQuality)
		app.DataIngest.SetConnectorHealthObserver(app.DataQuality)
	}
	cleanupOnFailure := true
	defer func() {
		if cleanupOnFailure {
			app.Close()
		}
	}()
	app.Home = home.New(ctx)
	app.IAM = iam.New(ctx)
	app.IAM.BindAudit(app.Audit)
	app.Launchpad = launchpad.New(ctx, store)
	app.Launchpad.SetAppGatewayConfig(c.AppGateway)
	app.Launchpad.SetShortcutIconSecret(c.Security.JwtSecret)
	if managedMQTT {
		app.MQTT = mqtt.New(ctx, app.Auth, cacheClient, c.Gateway.EmqxUrl)
	} else {
		app.MQTT = mqtt.NewDisabled()
	}
	app.OAuth = oauth.New(ctx)
	app.TenantPGRegistry, err = tenantpg.NewRegistry(tenantpg.Config{
		UnsDbUrl:       c.Database.UnsDbUrl,
		RoleSecret:     c.TenantPG.RoleSecret,
		ConnectTimeout: c.TenantPG.ConnectTimeout,
		MaxOpenConns:   c.TenantPG.MaxOpenConns,
		MaxIdleConns:   c.TenantPG.MaxIdleConns,
		ConnCacheSize:  c.TenantPG.ConnCacheSize,
	})
	if err != nil {
		_ = cacheClient.Close()
		store.Close()
		return nil, fmt.Errorf("init tenantpg registry: %w", err)
	}
	app.TenantPGLifecycle = tenantpg.NewLifecycle(app.TenantPGRegistry, c.TenantPG.RoleSecret)
	app.Project = project.New(ctx, app.TenantPGLifecycle, c.Database.UnsDbUrl, c.TenantPG.RoleSecret, app.IAM)
	app.Project.SetAppGatewayConfig(c.AppGateway)
	app.UNS = uns.New(ctx, app.DataIngest)
	app.UNS.DisableLegacyFlows()
	app.UnsMeta = unsmeta.New()
	if err := unsmeta.ConfigureSampleAdmissionCache(store.UnsDB()); err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize sample admission cache: %w", err)
	}
	app.MCPOAuth = mcpoauth.New(ctx, app.Auth, c.MCP)
	app.MCPOAuth.BindAudit(app.Audit)
	app.UnsV2 = unsv2.New(app.UnsMeta, app.MCPOAuth.RefreshSubject, app.Auth)
	app.UnsV2.SetQueryCursorSecret(c.Security.JwtSecret)
	app.UnsV2.SetRecordChangesCursorSecret(c.Security.JwtSecret)
	if c.SourceStream.SampleCacheTTLSeconds > 0 {
		if err := app.UnsV2.SetSampleCacheTTL(time.Duration(c.SourceStream.SampleCacheTTLSeconds) * time.Second); err != nil {
			app.Close()
			return nil, fmt.Errorf("configure Sample realtime cache: %w", err)
		}
	}
	if err := repo.ConfigureRecordChangeNotifier(store.UnsDB(), app.UnsV2.NotifyRecordChanges, app.UnsV2.ObserveRecordWrites); err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize record notifications: %w", err)
	}
	if err := app.UnsV2.ConfigureSampleRealtime(store.UnsDB()); err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize sample realtime notifications: %w", err)
	}
	app.MCP, err = mcpserver.New(app.UnsV2, c.ProductVersion, c.MCP)
	if err != nil {
		return nil, fmt.Errorf("initialize MCP: %w", err)
	}
	app.MCP.SetOAuthInfo(app.MCPOAuth.Info)
	if err = app.initializeNativeApps(ctx); err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize native Apps: %w", err)
	}
	if c.SourceStream.NATSURL != "" {
		if err := app.DataIngest.EnableResourceEvents(ctx); err != nil {
			return nil, fmt.Errorf("enable native resource events: %w", err)
		}
	}
	sourceRuntime := sourceprotocol.New()
	// Every out-of-process adapter lives in the one source-runtime process.
	app.SourceModbus = sourceprotocol.NewRemoteModbus(c.SourceStream.RuntimeSocket)
	sourceRuntime.Register(sourcestream.ModbusTCP, app.SourceModbus)
	opcuaRuntime := sourceprotocol.NewOPCUA(c.SourceStream.RuntimeSocket)
	sourceRuntime.Register(sourcestream.OPCUA, opcuaRuntime)
	sourceRuntime.RegisterServer(sourcestream.OPCUA, opcuaRuntime)
	// Fieldbus protocols share the one runtime socket; each driver forwards to
	// its own prefix of the unified service.
	sourceRuntime.Register(sourcestream.OPCDA, sourceprotocol.NewRemoteFieldbus(c.SourceStream.RuntimeSocket, sourcestream.OPCDA))
	sourceRuntime.Register(sourcestream.S7, sourceprotocol.NewRemoteFieldbus(c.SourceStream.RuntimeSocket, sourcestream.S7))
	sourceRuntime.Register(sourcestream.Kafka, sourceprotocol.KafkaDriver{})
	tcpRuntime := &sourceprotocol.TCPDriver{PortStart: c.SourceStream.TCPPortStart, PortEnd: c.SourceStream.TCPPortEnd}
	sourceRuntime.Register(sourcestream.TCP, tcpRuntime)
	sourceRuntime.RegisterServer(sourcestream.TCP, tcpRuntime)
	for _, protocol := range sourcestream.IndustrialReadProtocols() {
		sourceRuntime.Register(protocol, sourceprotocol.NewRemoteFieldbus(c.SourceStream.RuntimeSocket, protocol))
	}
	sourceRuntime.Register(sourcestream.KNXnet, sourceprotocol.NewRemoteFieldbus(c.SourceStream.RuntimeSocket, sourcestream.KNXnet))
	sourceRuntime.Register(sourcestream.BACnet, sourceprotocol.NewRemoteFieldbus(c.SourceStream.RuntimeSocket, sourcestream.BACnet))
	// Device-facing Server Sources share EMQX, but use isolated namespaces.
	// The bridge uses private platform credentials, never device credentials.
	var localBrokerEndpoint string
	if managedMQTT && !broker.WebSocket() {
		if broker.TLS() {
			broker.Scheme = "mqtts"
		} else {
			broker.Scheme = "mqtt"
		}
		sourceRuntime.RegisterServer(sourcestream.MQTT, sourceprotocol.MQTTServerDriver{
			Endpoint:   broker.URL(),
			Credential: sourcestream.Credential{Kind: "basic", Username: c.DataIngest.MqttUsername, Secret: c.DataIngest.MqttPassword},
		})
		localBrokerEndpoint = broker.URL()
	}
	app.SourceStream = sourcestream.New(sourceRuntime, app.StreamExecutor, c.SourceStream.CredentialKey)
	if err := app.SourceStream.ConfigureLocalBroker(ctx, localBrokerEndpoint); err != nil {
		app.Close()
		return nil, fmt.Errorf("configure built-in MQTT Source: %w", err)
	}
	app.SourceStream.SetProgramAuthorityResolver(func(ctx context.Context, ref repo.ProgramAuthorityRef) (contextx.Subject, error) {
		subject, err := app.Auth.ResolveProgramAuthority(ctx, ref)
		if auth.IsUnauthorized(err) {
			return contextx.Subject{}, sourcestream.ErrForbidden
		}
		return subject, err
	})
	if app.NativeAppManagement != nil {
		app.NativeAppManagement.SetSourceRuntime(app.SourceStream)
	}
	app.UnsV2.SetSourceRuntime(app.SourceStream)
	app.SourceStream.SetProgramUNS(func(ctx context.Context, id int64) (json.RawMessage, error) {
		node, err := repo.NewUnsRepo(ctx).GetUnsNode(ctx, id, false)
		if err != nil || node.Type != 2 {
			if err != nil {
				return nil, err
			}
			return nil, repo.ErrInvalidArgument
		}
		payload, err := app.DataIngest.LastPayload(ctx, node)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"topicId": fmt.Sprint(id), "hasData": len(payload) > 0, "data": payload})
	}, app.DataIngest)
	app.MQTT.SetSourceAccess(app.SourceStream)
	app.Cluster = cluster.New(ctx, c.Cluster, c.DataIngest, fleetAgentClient)
	app.MQTT.SetFleetAccess(app.Cluster)
	app.Unstemplate = unstemplate.New(app.UnsV2, app.Asset, app.Cluster.InitialCollectionStorageTarget)
	if app.NativeAppManagement != nil {
		app.NativeAppManagement.BindInitialStorageTarget(app.Cluster.InitialCollectionStorageTarget)
	}
	if err := app.SourceStream.ConfigureEdgeSourcePush(app.Cluster.EdgeSourcePushDestination, c.Cluster.TLSCAFile); err != nil {
		app.Close()
		return nil, err
	}
	app.startCollectionAlarms(ctx)
	if runtimeenv.IsK3s() {
		app.Cluster.BindK3sRuntime(k3sruntime.New())
	}
	app.UnsV2.SetEdgeConfigHandler(app.Cluster.EdgeConfig)
	app.UnsV2.SetEdgeDirectory(app.Cluster.DiscoverCloudEdges)
	app.Cluster.SetFleetControlSubject(app.MCPOAuth.RefreshSubject)
	app.SourceStream.SetRemoteControlAccess(app.Cluster.CheckFleetControlAccess)
	app.SourceStream.SetCenterSourceTransport(app.Cluster.CenterSourceCall)
	app.SourceStream.SetCloudOutputDescriber(app.Cluster.DescribeProgramCloudOutput)
	if err := repo.ConfigureCollectionStorageReader(repo.GetUnsConn(ctx), app.Cluster.ReadCollectionStorage); err != nil {
		panic(err)
	}
	app.MCP.SetFleet(&fleetapi.Service{Cluster: app.Cluster, Uns: app.UnsV2, SourceStream: app.SourceStream, Audit: app.Audit})
	app.Cluster.BindAudit(app.Audit)
	app.Gateway = domaingateway.New(ctx)
	app.HTTPGateway = gateway.NewHTTPGateway(ctx, c.Gateway, app.Auth, app.Permission,
		gateway.NewS3Proxy(c.Storage.Driver, c.Storage.S3.Endpoint, c.Storage.S3.Bucket, c.Storage.S3.PublicBucket),
		nil)
	if app.NativeApps != nil {
		app.HTTPGateway.BindNativeApps(app.NativeApps)
	}
	if c.SourceStream.NATSURL != "" {
		app.HTTPGateway.DisableLegacyFlows()
	}
	if product.ProfileFor(runtimeenv.Edition()).AllowsCapability("appCatalog") {
		app.AppGateway = appgateway.NewGateway(c)
		if app.NativeApps != nil {
			app.HTTPGateway.BindNativeEntries(app.AppGateway, app.Cache, c.NativeApps.CredentialKey, c.Cluster.ExternalHTTPBaseURL)
			app.NativeApps.BindAccessGateway(app.AppGateway)
		}
	}
	registerEventHandlers(app)
	app.OutboxWorker = newOutboxWorker(app)
	// Slow SMTP/HTTP destinations must not block platform jobs or inbox delivery.
	app.ConnectorWorker = infraoutbox.NewWorker(ctx, infraoutbox.WithBatchSize(1), infraoutbox.WithCompletedRetention(24*time.Hour))
	app.ConnectorWorker.Register(connector.DeliveryEvent, app.Connectors.HandleDelivery)
	app.AuditOutboxWorker = newAuditOutboxWorker(app)
	app.UnsPhysicalOutboxWorker = newUnsPhysicalOutboxWorker(app)
	app.Lineage = newLineageService(app)
	app.LineageOutboxWorker = newLineageOutboxWorker(app)
	startDataIngest := app.DataIngest.Start
	if runtimeenv.IsK3s() {
		startDataIngest = app.DataIngest.StartWithBackgroundMQTT
	}
	if err := startDataIngest(ctx); err != nil {
		app.Close()
		return nil, fmt.Errorf("start dataingest: %w", err)
	}
	if err := app.SourceStream.StartProgramExecutions(ctx); err != nil {
		app.Close()
		return nil, fmt.Errorf("start Stream execution ownership: %w", err)
	}
	if c.SourceStream.NATSURL != "" {
		worker, err := sourcestreamworker.Start(ctx, c.SourceStream.NATSURL, app.SourceStream, app.DataIngest)
		if err != nil {
			app.Close()
			return nil, fmt.Errorf("start source stream worker: %w", err)
		}
		app.SourceStreamWorker = worker
		app.SourceStream.SetAsyncReady(worker.Ready)
		app.SourceStream.SetWatchState(worker.WatchState)
	}
	// Source HTTP routes are synchronous and remain independent of NATS.
	app.SourceStream.StartHTTPServers(ctx)
	app.UnsV2.Start(ctx)
	if app.NativeApps != nil {
		go func() {
			if err := app.NativeApps.Restore(ctx); err != nil {
				logx.Errorf("native App restore failed: %v", err)
			}
		}()
	}
	app.StartClusterAsync()
	app.StartAppGatewayAsync()
	app.StartOutboxWorkerAsync()
	if app.Notify != nil {
		// 定时发送扫描（TASK-030）：每分钟触发到期公告投递
		go app.Notify.StartScheduler(ctx)
	}
	cleanupOnFailure = false
	return app, nil
}

func (a *App) StartClusterAsync() {
	if a == nil || a.Cluster == nil {
		return
	}
	a.Cluster.StartCollaborationWorker()
}

func (a *App) StartAppGatewayAsync() {
	if a == nil || a.AppGateway == nil {
		return
	}
	go func() {
		time.Sleep(1 * time.Second)
		if err := a.AppGateway.Start(); err != nil {
			logx.Errorf("start app gateway: %v", err)
		}
	}()
}

func (a *App) StartOutboxWorkerAsync() {
	if a == nil {
		return
	}
	if a.OutboxWorker != nil {
		a.OutboxWorker.Start(context.Background())
	}
	if a.ConnectorWorker != nil {
		a.ConnectorWorker.Start(context.Background())
	}
	if a.AuditOutboxWorker != nil {
		a.AuditOutboxWorker.Start(context.Background())
	}
	if a.UnsPhysicalOutboxWorker != nil {
		a.UnsPhysicalOutboxWorker.Start(context.Background())
	}
	if a.LineageOutboxWorker != nil {
		a.LineageOutboxWorker.Start(context.Background())
	}
	if a.Lineage != nil {
		a.Lineage.Start(context.Background())
	}
}

func (a *App) Close() {
	if a == nil {
		return
	}
	a.closeOnce.Do(func() {
		if a.stopCollectionAlarms != nil {
			a.stopCollectionAlarms()
		}
		if a.NativeAppManagement != nil {
			a.NativeAppManagement.Close()
		}
		if a.NativeApps != nil {
			a.NativeApps.Close()
		}
		if a.UnsV2 != nil {
			a.UnsV2.Close()
		}
		if a.SourceStreamWorker != nil {
			a.SourceStreamWorker.Close()
		}
		if a.SourceStream != nil {
			a.SourceStream.Close()
		}
		if a.OutboxWorker != nil {
			a.OutboxWorker.Stop()
		}
		if a.ConnectorWorker != nil {
			a.ConnectorWorker.Stop()
		}
		if a.AuditOutboxWorker != nil {
			a.AuditOutboxWorker.Stop()
		}
		if a.UnsPhysicalOutboxWorker != nil {
			a.UnsPhysicalOutboxWorker.Stop()
		}
		if a.Lineage != nil {
			a.Lineage.Close()
		}
		if a.LineageOutboxWorker != nil {
			a.LineageOutboxWorker.Stop()
		}
		if a.Cluster != nil {
			a.Cluster.Close()
		}
		if a.DataIngest != nil {
			a.DataIngest.Close()
		}
		if a.DataQuality != nil {
			a.DataQuality.Close()
		}
		if a.TenantPGRegistry != nil {
			_ = a.TenantPGRegistry.Close()
		}
		if a.Cache != nil {
			_ = a.Cache.Close()
		}
		if a.Store != nil {
			a.Store.Close()
		}
	})
}

func (a *App) Readiness(ctx context.Context) (map[string]string, error) {
	details, err := a.coreReadiness(ctx)
	if err != nil {
		return nil, err
	}
	return a.dependencyReadiness(ctx, details)
}

// PodReadiness keeps independent K3s dependencies from removing the Backend
// Service endpoint. Detailed readiness and capability checks remain separate.
func (a *App) PodReadiness(ctx context.Context) (map[string]string, error) {
	if !runtimeenv.IsK3s() {
		return a.Readiness(ctx)
	}
	details, err := a.coreReadiness(ctx)
	if err != nil {
		return nil, err
	}
	if a.Config.SourceStream.ResolvedExecutorMode() == "local" {
		if err := a.streamExecutorReadiness(ctx, details); err != nil {
			return nil, err
		}
	}
	return details, nil
}

func (a *App) coreReadiness(ctx context.Context) (map[string]string, error) {
	if err := a.Store.Ping(ctx); err != nil {
		return nil, err
	}
	if err := a.Cache.Ping(ctx); err != nil {
		return nil, err
	}
	details := map[string]string{"db": "ok", "cache": "ok"}
	return details, nil
}

func (a *App) dependencyReadiness(ctx context.Context, details map[string]string) (map[string]string, error) {
	if a.Config.Cluster.HeadscaleOrigin != "" {
		if a.Cluster == nil || !a.Cluster.HeadscaleReady() {
			return nil, errors.New("Headscale Fleet connection is not ready")
		}
		details["headscale"] = "ok"
	}
	if a.SourceStream != nil {
		if !a.SourceStream.ProgramExecutionReady() {
			return nil, sourcestream.ErrUnavailable
		}
		details["streamExecution"] = "ok"
	}
	// Synchronous Modbus operations do not depend on the NATS worker.
	if a.SourceModbus == nil {
		return nil, sourcestream.ErrUnavailable
	}
	if err := a.SourceModbus.Ready(ctx); err != nil {
		return nil, err
	}
	details["sourceModbus"] = "ok"
	if a.Config.SourceStream.NATSURL != "" {
		if a.SourceStreamWorker == nil || !a.SourceStreamWorker.Ready() {
			return nil, sourcestream.ErrUnavailable
		}
		if err := a.streamExecutorReadiness(ctx, details); err != nil {
			return nil, err
		}
		if err := sourceprotocol.NewOPCUA(a.Config.SourceStream.RuntimeSocket).Ready(ctx); err != nil {
			return nil, err
		}
		details["sourceStream"] = "ok"
		details["sourceOPCUA"] = "ok"
	}
	return details, nil
}

func (a *App) streamExecutorReadiness(ctx context.Context, details map[string]string) error {
	if a.StreamExecutor == nil {
		return sourcestream.ErrUnavailable
	}
	if err := a.StreamExecutor.Ready(ctx); err != nil {
		return err
	}
	details["streamExecutor"] = "ok"
	return nil
}

func (a *App) Ready(ctx context.Context) error {
	_, err := a.Readiness(ctx)
	return err
}
