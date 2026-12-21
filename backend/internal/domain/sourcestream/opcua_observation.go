package sourcestream

import (
	"context"
	"errors"
	"github.com/gopcua/opcua/ua"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"

	"backend/internal/domain/sourcehealth"
	"backend/internal/infra/loglimit"
	"backend/internal/repo"
)

type OPCUAReadBatch = sourcehealth.OPCUAReadBatch

type opcuaObservationKey struct{}

const (
	opcuaObservationInterval = 5 * time.Second
	OPCUAWatchQueueFull      = "TIER0_OPCUA_WATCH_QUEUE_FULL"
	OPCUAWatchInitQueueFull  = "TIER0_OPCUA_WATCH_INIT_QUEUE_FULL"
	OPCUAWatchEventTooLarge  = "TIER0_OPCUA_WATCH_EVENT_TOO_LARGE"
)

var opcuaShortRead = regexp.MustCompile(`^incomplete OPC UA Read response: requested [0-9]{1,8}, received [0-9]{1,8} entries \([0-9]{1,8} point results\)$`)

// Stream readers can see protocol status and counts. Native transport and device
// messages can contain credentials, endpoint URLs, or another Stream's NodeIds.
var opcuaPublicStatuses = func() map[string]string {
	statuses := map[string]string{"GOOD": "The operation succeeded.", "BAD": "The operation failed.", "UNCERTAIN": "The operation was uncertain."}
	for _, status := range ua.StatusCodes {
		statuses[strings.ToUpper(strings.TrimPrefix(status.Name, "Status"))] = status.Text
	}
	return statuses
}()

func publicOPCUADiagnostic(native *NativeErrorDetail) (string, string) {
	code, _, _ := strings.Cut(native.Code, "#")
	if text, ok := opcuaPublicStatuses[strings.ToUpper(code)]; ok {
		return code, text
	}
	switch code {
	case OPCUAWatchQueueFull:
		return code, "OPC UA watch buffer is full."
	case OPCUAWatchInitQueueFull:
		return code, "OPC UA watch buffer is full during initialization."
	case OPCUAWatchEventTooLarge:
		return code, "OPC UA watch event exceeds the size limit."
	case "ENOTFOUND", "EAI_AGAIN", "ECONNREFUSED", "ECONNRESET", "ETIMEDOUT", "EHOSTUNREACH", "ENETUNREACH":
		return code, "OPC UA transport error."
	}
	// The runtime can report end-of-stream without a driver code. Match only
	// the standard sentinel text, never publish the original transport message.
	if code == "" && (native.Message == io.EOF.Error() || native.Message == io.ErrUnexpectedEOF.Error()) {
		return "EOF", "The connection closed before the OPC UA response was complete."
	}
	if opcuaShortRead.MatchString(native.Message) {
		return "", native.Message
	}
	if native.Message == context.DeadlineExceeded.Error() {
		return "", native.Message
	}
	return "", ""
}

var opcuaObservationLog = loglimit.New("source_stream.opcua_observation")

// One recorder belongs to one running watch. Only immutable, coalesced
// snapshots reach the writer; database latency never holds a device response.
type opcuaWatchRecorder struct {
	scope, method string
	batches       []sourcehealth.OPCUAObservation
	pendingMu     sync.Mutex
	pending       sourcehealth.OPCUAAcquisition
}

func recordOPCUAWatch(ctx context.Context, sourceID, revision int64, def RuntimeSource, targets []ExecutionRef) (context.Context, func()) {
	if len(targets) == 0 || def.Protocol != OPCUA || def.ConnectionRole() != ClientRole {
		return ctx, func() {}
	}
	method := def.WatchMethod
	if method == "" {
		method = "subscribe"
		if def.WatchDiscovery != nil {
			method = "poll"
		}
	}
	scope := "stream"
	if len(targets) > 1 {
		scope = "shared"
	}
	recorder := &opcuaWatchRecorder{method: method, scope: scope}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(opcuaObservationInterval)
		defer ticker.Stop()
		for {
			var stopping bool
			select {
			case <-ticker.C:
			case <-stop:
				stopping = true
			}
			recorder.pendingMu.Lock()
			snapshot := recorder.pending
			recorder.pending = sourcehealth.OPCUAAcquisition{}
			recorder.pendingMu.Unlock()
			if snapshot.Latest != nil {

				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				var err error
				for _, target := range targets {
					targetErr := repo.NewSourceStreamRepo(writeCtx).RecordStreamOPCUAAcquisition(writeCtx, target.StreamID, target.VersionID, target.EntryID, sourceID, revision, snapshot)
					if targetErr != nil && !errors.Is(targetErr, repo.ErrConflict) {
						err = targetErr
						break
					}
				}
				cancel()
				if err != nil && !errors.Is(err, repo.ErrConflict) {
					opcuaObservationLog.Errorf(ctx, "Cannot save OPC UA acquisition observation: source=%d revision=%d", sourceID, revision)
					recorder.pendingMu.Lock()
					recorder.pending.Merge(snapshot)
					recorder.pendingMu.Unlock()
				}
			}
			if stopping {
				return
			}
		}
	}()
	return context.WithValue(ctx, opcuaObservationKey{}, recorder), func() { close(stop); <-done }
}

func HasOPCUAWatchObserver(ctx context.Context) bool {
	return ctx.Value(opcuaObservationKey{}) != nil
}

func ReportOPCUAReadBatch(ctx context.Context, batch OPCUAReadBatch) {
	r, ok := ctx.Value(opcuaObservationKey{}).(*opcuaWatchRecorder)
	if !ok || ctx.Err() != nil {
		return
	}
	if batch.BatchNumber == 1 {
		// Pending snapshots and the writer may still own the previous cycle.
		r.batches = nil
	}
	if batch.BatchNumber != len(r.batches)+1 || batch.BatchNumber > batch.Total {
		return
	}
	if batch.StatusCode != "" {
		batch.StatusCode, _ = publicOPCUADiagnostic(&NativeErrorDetail{Code: batch.StatusCode})
	}
	obs := sourcehealth.OPCUAObservation{Method: r.method, Scope: r.scope, Stage: "read", ObservedAt: batch.ObservedAt, ReadBatch: &batch, Code: batch.StatusCode}
	r.batches = append(r.batches, obs)
	fail := (batch.StatusCode != "" && batch.StatusCode != "Good") || batch.Unknown != 0
	r.enqueue(obs, fail, true)
}

// Readiness is an independently observed initialization result. No point
// counts are inferred for subscription watches, transport or session errors.
func ReportOPCUAWatchResult(ctx context.Context, err error) {
	r, ok := ctx.Value(opcuaObservationKey{}).(*opcuaWatchRecorder)
	if !ok || ctx.Err() != nil {
		return
	}
	obs := sourcehealth.OPCUAObservation{Method: r.method, Scope: r.scope, Stage: "watch", ObservedAt: time.Now().UnixMilli()}
	if err != nil {
		if n := len(r.batches); n > 0 {
			prev := r.batches[n-1]
			if prev.Code != "" && prev.Code != "Good" || prev.ReadBatch.Unknown > 0 {
				// The trailing error envelope describes the same service call.
				obs = prev
			}
		}
		if native := NativeErrorInfo(err); native != nil {
			code, message := publicOPCUADiagnostic(native)
			if code != "" {
				obs.Code = code
			}
			obs.Message = message
			if obs.Message == "" {
				switch {
				case errors.Is(err, ErrDeviceConnect):
					obs.Message = "OPC UA connection failed."
				case errors.Is(err, ErrDeviceSession):
					obs.Message = "OPC UA session failed."
				case errors.Is(err, ErrCredential):
					obs.Message = "OPC UA authentication failed."
				case errors.Is(err, ErrUnavailable):
					obs.Message = "OPC UA runtime unavailable."
				default:
					obs.Message = "OPC UA watch failed."
				}
			}
		}
	}
	r.enqueue(obs, err != nil, len(r.batches) > 0)
}

func (r *opcuaWatchRecorder) enqueue(obs sourcehealth.OPCUAObservation, failure, withBatches bool) {
	update := sourcehealth.OPCUAAcquisition{Latest: &obs}
	if failure {
		update.LastFailure = &obs
	}
	if withBatches {
		update.Batches = r.batches
	}
	r.pendingMu.Lock()
	r.pending.Merge(update)
	r.pendingMu.Unlock()
}
