package cluster

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"

	"backend/internal/config"
	auditdomain "backend/internal/domain/audit"
	"backend/internal/infra/outbox"
	"backend/internal/repo"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"
)

type Service struct {
	fleetExecution     atomic.Pointer[http.Handler]
	management         fleetManagement
	data               fleetData
	connectionMu       sync.Mutex
	fleetTokens        map[string]cachedFleetToken
	fleetTokenRefresh  singleflight.Group
	storageLimits      storageBatchLimits
	storagePeers       map[storageConnection]storagePeerLimits
	storagePagePool    *storagePageTransport
	storageWindow      storageWindowController
	sampleAppendCredit *semaphore.Weighted
	sampleAppendSlots  chan struct{}
	audit              *auditdomain.Service
	cfg                config.ClusterConf
	ingestCfg          config.DataIngestConf
	fleetRepo          *repo.FleetRepo
	localAgent         LocalFleetAgent
	overlay            fleetOverlay
	mu                 sync.Mutex
	storageMu          sync.Mutex
	storageOnce        sync.Once
	storageWake        storageSignals
	storageCtx         context.Context
	storageCancel      context.CancelFunc
	storageWg          sync.WaitGroup
	storageWorker      *outbox.Worker
	storageStarted     bool
	storageClosed      bool
	collabStarted      bool
	closeOnce          sync.Once
	closed             chan struct{}
}

func New(ctx context.Context, cfg config.ClusterConf, ingestCfg config.DataIngestConf, localAgent LocalFleetAgent) *Service {
	service := &Service{
		cfg:           cfg,
		ingestCfg:     ingestCfg,
		fleetRepo:     repo.NewFleetRepo(ctx),
		localAgent:    localAgent,
		storageLimits: loadStorageBatchLimits(),
		closed:        make(chan struct{}),
	}
	return service
}

var (
	ErrInvalid                 = errors.New("invalid cluster request")
	ErrInvalidJSON             = errors.New("invalid cluster json")
	ErrUnauthorized            = errors.New("invalid cluster token")
	ErrScopeRevisionConflict   = errors.New("FLEET_UNS_SCOPE_REVISION_CONFLICT")
	ErrAccountRevisionConflict = errors.New("FLEET_ACCOUNT_ASSIGNMENT_REVISION_CONFLICT")
	ErrAccountNotAssignable    = errors.New("FLEET_ACCOUNT_NOT_ASSIGNABLE")
	ErrFleetNodeQuotaExceeded  = errors.New("FLEET_NODE_QUOTA_EXCEEDED")
	ErrFleetNodeOnline         = errors.New("FLEET_NODE_ONLINE")
	ErrSyncNotActive           = errors.New("fleet sync connection is not active")
	ErrHostCannotConnect       = errors.New("cluster host cannot connect as child")
)

// BindAudit connects platform operation auditing before the cluster starts.
func (s *Service) BindAudit(service *auditdomain.Service) { s.audit = service }
