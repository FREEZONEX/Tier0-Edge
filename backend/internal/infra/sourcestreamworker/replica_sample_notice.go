package sourcestreamworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"backend/internal/domain/dataingest"
	"backend/internal/repo"
	"backend/internal/unsref"
	"github.com/nats-io/nats.go"
)

var errReplicaNoticeOwnerUnavailable = errors.New("SourceStream replica notification consumer ownership unavailable")

func startsReplicaSampleNotice(data []byte) bool {
	return bytes.HasPrefix(data, []byte(`{"origin":"replica-sample-batch",`))
}
func decodeReplicaSampleNotice(message *nats.Msg) (*repo.ReplicaSampleNotice, error) {
	notice := new(repo.ReplicaSampleNotice)
	if len(message.Data) > repo.ReplicaSampleNoticeMaxBytes || decodeIngress(message.Data, notice) != nil {
		return notice, errIngressJSON
	}
	if notice.Origin != repo.ReplicaSampleNoticeOrigin || notice.Version != repo.ReplicaSampleNoticeVersion ||
		notice.BatchID == "" || len(notice.BatchID) > 512 || !unsref.ValidMetadataID(notice.CollectionID) ||
		notice.MetadataTopicID != "" && !unsref.ValidMetadataID(notice.MetadataTopicID) ||
		notice.Page < 0 || notice.Page > repo.MaxCollectionStorageSampleBatch || notice.Count < 1 ||
		notice.Count > repo.ReplicaSampleNoticeMaxItems || notice.ReceivedAt.IsZero() ||
		notice.MessageID != notice.ExpectedMessageID() || message.Header.Get(nats.MsgIdHdr) != notice.MessageID ||
		message.Subject != repo.MetadataEventSubject(notice.MetadataTopicID, notice.CollectionID) {
		return notice, repo.ErrInvalidArgument
	}
	return notice, nil
}

func (w *Worker) processReplicaSampleNotice(ctx context.Context, message *nats.Msg, metadata *nats.MsgMetadata, notice *repo.ReplicaSampleNotice) error {
	if notice.MetadataTopicID == "" {
		// The internal Collection route has no deployable script. Validate the
		// committed envelope without decoding business values or producing N ACKs.
		var members []json.RawMessage
		if decodeIngress(notice.Samples, &members) != nil || len(members) != notice.Count {
			return errIngressJSON
		}
		return nil
	}
	var members []repo.ReplicaSampleNotification
	if decodeIngress(notice.Samples, &members) != nil || len(members) != notice.Count {
		return errIngressJSON
	}
	for _, member := range members {
		if !unsref.ValidMetadataID(member.RecordID) || member.Time <= 0 || member.Time > 253402300799999 ||
			member.ReceivedAt <= 0 || member.ReceivedAt > notice.ReceivedAt.UnixMilli() ||
			len(member.Quality) > 64 || len(member.Sample) == 0 || member.Sample[0] != '{' {
			return repo.ErrInvalidArgument
		}
	}
	for _, member := range members {
		deadline := w.policy.ingressDeadline(time.UnixMilli(member.ReceivedAt), metadata.Timestamp)
		if !time.Now().Before(deadline) {
			continue
		}
		// Retain the original logical event's JSON representation and identity. A
		// partially expanded broker batch safely re-enters existing program receipts.
		raw, err := repo.ReplicaSampleLogicalEvent(notice.CollectionID, notice.MetadataTopicID, member)
		if err != nil {
			return errIngressJSON
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var event dataingest.StreamEvent
		if decoder.Decode(&event) != nil {
			return errIngressJSON
		}
		expiry, cancelExpiry := context.WithDeadline(ctx, deadline)
		bounded, cancel := context.WithTimeout(expiry, workerOperationTimeout)
		err = w.service.MatchProgramEvent(bounded, event, w.sink)
		cancel()
		cancelExpiry()
		if !time.Now().Before(deadline) {
			continue
		}
		if err == nil {
			continue
		}
		terminal, class, reason := failureDisposition(err)
		if !terminal {
			return err
		}
		// A definite failure isolates this logical point, not the valid suffix.
		// DLQ identity is stable across replay of the surrounding physical envelope.
		dead := nats.NewMsg("tier0.dlq." + metadata.Stream)
		dead.Data = raw
		dead.Header.Set(nats.MsgIdHdr, "replica-sample-dlq:"+event.MessageID)
		dead.Header.Set("Tier0-Original-Subject", message.Subject)
		dead.Header.Set("Tier0-Error", "SourceStream.executionFailed")
		dead.Header.Set("Tier0-Failure-Class", class)
		dead.Header.Set("Tier0-Error-Reason", reason)
		dead.Header.Set("Tier0-Delivery-Count", strconv.FormatUint(metadata.NumDelivered, 10))
		if _, err := w.js.PublishMsg(dead, nats.Context(ctx)); err != nil {
			return err
		}
	}
	return nil
}
