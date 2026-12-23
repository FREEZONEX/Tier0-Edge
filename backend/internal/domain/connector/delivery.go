package connector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"backend/internal/repo"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const DeliveryEvent = "connector.deliver"

type Message struct {
	Title, Content string
	Severity       string
	Timestamp      int64
	// Alarm values are captured before enqueue. Empty fields represent missing
	// data, while a reported zero is the string "0". They are never read from
	// manual send requests or refreshed on retries.
	DeviceName string `json:",omitempty"`
	StreamName string `json:",omitempty"`
	PointName  string `json:",omitempty"`
	Value      string `json:",omitempty"`
	Threshold  string `json:",omitempty"`
	Unit       string `json:",omitempty"`
}

func TestMessage() Message {
	// Keep the existing connectivity test identifiable and supply example
	// readings when an administrator tries a point-specific template.
	return Message{
		Title: "Tier0", Content: "Connector test", Severity: "warning", Timestamp: time.Now().UnixMilli(),
		DeviceName: "Test compressor 2", StreamName: "Test stream", PointName: "Discharge temperature",
		Value: "92.6", Threshold: "85", Unit: "°C",
	}
}

type SendInput struct {
	ID       string
	Revision int64
	Message
	IdempotencyKey, Source, Actor string
}

func (s *Service) Send(ctx context.Context, in SendInput) (string, error) {
	in.Title = strings.TrimSpace(in.Title)
	in.Content = strings.TrimSpace(in.Content)
	if in.Title == "" || in.Content == "" || strings.ContainsAny(in.Title, "\r\n\x00") || utf8.RuneCountInString(in.Title) > 200 ||
		utf8.RuneCountInString(in.Content) > 10000 || strings.TrimSpace(in.IdempotencyKey) == "" || len(in.IdempotencyKey) > 128 ||
		in.Actor == "" || in.ID == "" || in.Revision < 1 {
		return "", repo.ErrInvalidArgument
	}
	if limited, err := s.limiter.Hit(ctx, in.Source+":"+in.Actor); err != nil {
		return "", err
	} else if limited {
		return "", ErrRateLimit
	}
	var id string
	err := s.store.Transaction(ctx, func(tx *gorm.DB) error {
		row, err := repo.NewConnectorRepo(tx).Get(ctx, in.ID)
		if err != nil {
			return err
		}
		if !row.Enabled || row.Revision != in.Revision {
			return repo.ErrConflict
		}
		id, err = s.enqueue(ctx, tx, row, in)
		return err
	})
	return id, err
}

func digest(values ...string) string {
	b, _ := json.Marshal(values)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Service) enqueue(ctx context.Context, tx *gorm.DB, row repo.Connector, in SendInput) (string, error) {
	d := repo.ConnectorDelivery{ID: uuid.NewString(), ConnectorID: row.ID, Revision: row.Revision, Name: row.Name, Kind: row.Kind,
		Source: in.Source, Status: "pending", RequestHash: digest(row.ID, in.Source, in.Actor, in.IdempotencyKey), ContentHash: digest(in.Title, in.Content)}
	if in.Timestamp == 0 {
		in.Timestamp = time.Now().UnixMilli()
	}
	sealed, err := s.seal("message", d.ID, in.Message)
	if err != nil {
		return "", err
	}
	d.SealedMessage = sealed
	created, err := repo.NewConnectorRepo(tx).Reserve(ctx, &d)
	if err != nil || !created {
		return d.ID, err
	}
	return d.ID, repo.NewOutboxRepo(tx).EnqueueOutbox(ctx, repo.OutboxEvent{EventID: d.ID, EventType: DeliveryEvent, AggregateType: "connector", AggregateID: row.ID})
}

// QueueAlarm runs in the alarm receipt transaction. No network I/O here.
func (s *Service) QueueAlarm(ctx context.Context, tx *gorm.DB, nodeID, eventID string, ids []string, message func() (Message, error)) error {
	destinations, err := repo.NewConnectorRepo(tx).EnabledByIDs(ctx, ids)
	if err != nil || len(destinations) == 0 {
		return err
	}
	msg, err := message()
	if err != nil {
		return err
	}
	for _, row := range destinations {
		if _, err = s.enqueue(ctx, tx, row, SendInput{Source: "alarm", Actor: nodeID, IdempotencyKey: eventID, Message: msg}); err != nil {
			return err
		}
	}
	return nil
}

// A replay may observe a receipt already committed before the outbox ACK.
// Never redirect a queued message to an edited or re-enabled destination.
func (s *Service) HandleDelivery(ctx context.Context, event repo.OutboxEvent) error {
	d, err := s.store.Delivery(ctx, event.EventID)
	if err != nil {
		return err
	}
	if d.Status != "pending" && d.Status != "retrying" {
		return nil
	}
	row, err := s.store.Get(ctx, d.ConnectorID)
	if errors.Is(err, repo.ErrNotFound) || err == nil && (!row.Enabled || row.Revision != d.Revision) {
		d.Status, d.Error, d.SealedMessage = "canceled", "destination changed or disabled", nil
		return s.store.Record(ctx, d)
	}
	if err != nil {
		return err
	}
	var cfg Config
	var msg Message
	if err = s.open("config", row.ID, row.SealedConfig, &cfg); err == nil {
		err = s.open("message", d.ID, d.SealedMessage, &msg)
	}
	if err == nil {
		err = s.transport(ctx, row.Kind, cfg, msg)
	}
	if ctx.Err() != nil && err != nil {
		return ctx.Err()
	}
	d.Attempts = event.Attempts + 1
	d.Status, d.Error = "sent", ""
	if err != nil {
		d.Status, d.Error = "retrying", err.Error()
		if d.Attempts >= 5 {
			d.Status = "failed"
		}
	}
	if d.Status != "retrying" {
		d.SealedMessage = nil
	}
	if saveErr := s.store.Record(context.WithoutCancel(ctx), d); saveErr != nil {
		return saveErr
	}
	return err
}
