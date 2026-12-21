package sourcestream

import (
	"context"
	"errors"
	"net"
	"strconv"
	"syscall"
	"time"

	"backend/internal/domain/collectionalarm"
	"backend/internal/repo"
	"backend/internal/streamexec"
)

func scheduledAlarmEntry(run repo.StreamRun, manifest streamexec.ProgramManifest) collectionalarm.Binding {
	if run.SourceID == 0 && run.InputResourceRef == "interval" && run.InputReceivedAt > 0 {
		for _, entry := range manifest.Entries {
			if entry.ID == run.EntryID && entry.Kind == "interval" && entry.IntervalMs > 0 {
				return collectionalarm.Binding{StreamID: run.StreamID, VersionID: run.VersionID,
					EntryID: run.EntryID, Generation: run.RolloutBindingIdentity}
			}
		}
	}
	return collectionalarm.Binding{}
}

func (s *Service) observePeriodicSourceRead(ctx context.Context, sourceID int64, entry collectionalarm.Binding, receiptMS int64, protocol Protocol, err error) {
	if !SupportsPeriodicSourceAlarm(protocol) {
		return
	}
	alarms := s.collectionAlarms
	if alarms == nil || ctx.Err() != nil || !alarms.WatchesPeriodicSource(sourceID, entry) {
		return
	}
	if ready, known := periodicSourceReadEvidence(protocol, err); known {
		alarms.ObservePeriodicSource(sourceID, entry, !ready, time.Now(), receiptMS)
	}
}

// SupportsPeriodicSourceAlarm identifies drivers that preserve the distinction
// between an upstream transport failure and an unavailable adapter or point.
func SupportsPeriodicSourceAlarm(protocol Protocol) bool {
	return protocol == OPCUA || protocol == ModbusTCP
}

func periodicSourceReadEvidence(protocol Protocol, err error) (ready, known bool) {
	if err == nil {
		return true, true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrUnavailable) || errors.Is(err, ErrUnknownResult) || errors.Is(err, ErrCredential) {
		return false, false
	}
	var lookup *net.DNSError
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return false, false
	}
	if errors.Is(err, ErrSourcePointRejected) {
		return true, true
	}
	if errors.Is(err, ErrSourceTransportDisconnected) || errors.As(err, &lookup) {
		return false, true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && sourceTransportErrno(errno) {
		return false, true
	}
	var native interface{ SourceError() (string, string) }
	if !errors.As(err, &native) {
		return false, false
	}
	code, _ := native.SourceError()
	switch code {
	case "ECONNREFUSED", "ECONNRESET", "ECONNABORTED", "EHOSTUNREACH", "ENETUNREACH", "EPIPE", "ENOTCONN", "ENOTFOUND", "EAI_AGAIN":
		return false, true
	case "BadConnectionClosed", "BadSecureChannelClosed", "BadServerNotConnected":
		return false, protocol == OPCUA
	case "BadNodeIdUnknown", "BadNotReadable", "BadAttributeIdInvalid":
		// These point-level statuses came from the OPC UA server, so its
		// transport is reachable even though this call yielded no good value.
		return protocol == OPCUA, protocol == OPCUA
	}
	numeric, err := strconv.ParseUint(code, 10, 32)
	return false, err == nil && sourceTransportErrno(syscall.Errno(numeric))
}

func sourceTransportErrno(errno syscall.Errno) bool {
	switch errno {
	case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
		syscall.EPIPE, syscall.ENOTCONN:
		return true
	case 10051, 10053, 10054, 10057, 10061, 10065: // Winsock network and connection failures.
		return true
	default:
		return false
	}
}
