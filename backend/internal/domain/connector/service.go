// Package connector owns named outbound destinations. A sender cannot set
// endpoint, headers, credentials or recipients in a delivery request.
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"backend/internal/domain/common"
	"backend/internal/domain/notify"
	"backend/internal/domain/sourcestream"
	"backend/internal/repo"

	"github.com/google/uuid"
)

type Service struct {
	store     *repo.ConnectorRepo
	cipher    *sourcestream.CredentialCipher
	limiter   notify.RateLimiter
	transport func(context.Context, string, Config, Message) error
}

func New(in any, key string) *Service {
	// A missing installation key must not prevent unrelated services starting.
	// SealSource/OpenSource fail closed when their cipher is nil.
	c, _ := sourcestream.NewCredentialCipher(key)
	return &Service{repo.NewConnectorRepo(in), c, notify.NewMemoryRateLimiter(), deliver}
}

type Option struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type Settings struct {
	Option
	Enabled          bool   `json:"enabled"`
	Config           Config `json:"config"`
	HasSigningSecret bool   `json:"hasSigningSecret"`
	HasPassword      bool   `json:"hasPassword"`
	InsecureHTTP     bool   `json:"insecureHttp,omitempty"`
}

func option(row repo.Connector) Option {
	return Option{row.ID, row.Revision, row.Name, row.Kind}
}

func (s *Service) Options(ctx context.Context) ([]Option, error) {
	rows, err := s.store.List(ctx, true)
	if err != nil {
		return nil, err
	}
	result := make([]Option, 0, len(rows))
	for _, row := range rows {
		result = append(result, option(row))
	}
	return result, nil
}

func (s *Service) List(ctx context.Context) ([]Settings, error) {
	rows, err := s.store.List(ctx, false)
	if err != nil {
		return nil, err
	}
	result := make([]Settings, 0, len(rows))
	for _, row := range rows {
		var cfg Config
		if err := s.open("config", row.ID, row.SealedConfig, &cfg); err != nil {
			return nil, err
		}
		view := Settings{Option: option(row), Enabled: row.Enabled, HasPassword: cfg.Password != "", HasSigningSecret: cfg.SigningSecret != ""}
		if row.Kind == "smtp" {
			view.Config = Config{Host: cfg.Host, Port: cfg.Port, Username: cfg.Username, From: cfg.From, To: cfg.To}
		}
		if isRobot(row.Kind) {
			view.Config = Config{
				TitleTemplate: cfg.TitleTemplate, MessageTemplate: cfg.MessageTemplate, MessageFormat: cfg.MessageFormat,
				DetailURL: cfg.DetailURL, MentionUsers: cfg.MentionUsers, MentionMobiles: cfg.MentionMobiles, SenderName: cfg.SenderName,
			}
		}
		if row.Kind == "webhook" {
			view.InsecureHTTP = strings.HasPrefix(strings.ToLower(cfg.URL), "http://")
			view.Config = Config{Method: cfg.Method, AuthType: cfg.AuthType, Username: cfg.Username, BodyTemplate: cfg.BodyTemplate}
			for _, h := range cfg.Headers {
				view.Config.Headers = append(view.Config.Headers, Header{Name: h.Name})
			}
		}
		result = append(result, view)
	}
	return result, nil
}

// Separate authenticated namespaces bind the ciphertext to a destination or
// receipt. Reuse the installation's existing credential key and AEAD.
func (s *Service) seal(scope, id string, value any) ([]byte, error) {
	b, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return s.cipher.SealSource("connector:"+scope+":"+id, sourcestream.Credential{Kind: "custom", Values: map[string]string{"data": string(b)}})
}

func (s *Service) open(scope, id string, b []byte, dst any) error {
	c, err := s.cipher.OpenSource("connector:"+scope+":"+id, b)
	if err != nil {
		return err
	}
	if json.Unmarshal([]byte(c.Values["data"]), dst) != nil {
		return sourcestream.ErrCredential
	}
	return nil
}

type SaveInput struct {
	Option
	Enabled                           bool
	Config                            Config
	ClearSigningSecret, ClearPassword bool
}

func (s *Service) Save(ctx context.Context, in SaveInput) (Option, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || common.ExceedNameLimit(in.Name) || strings.ContainsAny(in.Name, "\x00\r\n") {
		return Option{}, repo.ErrInvalidArgument
	}
	cfg, err := s.resolveConfig(ctx, in)
	if err != nil {
		return Option{}, err
	}
	if in.ID == "" {
		in.ID = uuid.NewString()
	}
	sealed, err := s.seal("config", in.ID, cfg)
	if err != nil {
		return Option{}, err
	}
	row := repo.Connector{ID: in.ID, Revision: in.Revision + 1, Name: in.Name, Kind: in.Kind, Enabled: in.Enabled, SealedConfig: sealed}
	return option(row), s.store.Save(ctx, row)
}

// TestWebhook sends the unsaved settings once. No draft credentials enter the
// delivery queue or history. Transport errors must never echo the endpoint.
func (s *Service) TestWebhook(ctx context.Context, in SaveInput, actor string) error {
	if actor == "" || (in.Kind != "webhook" && !isRobot(in.Kind)) {
		return repo.ErrInvalidArgument
	}
	if limited, err := s.limiter.Hit(ctx, "test:"+actor); err != nil {
		return err
	} else if limited {
		return ErrRateLimit
	}
	cfg, err := s.resolveConfig(ctx, in)
	if err != nil {
		return err
	}
	if err = s.transport(ctx, in.Kind, cfg, TestMessage()); err != nil {
		return fmt.Errorf("%w: %s", ErrTestFailed, err)
	}
	return nil
}

func (s *Service) resolveConfig(ctx context.Context, in SaveInput) (Config, error) {
	if (in.ID == "" && in.Revision != 0) || (in.ID != "" && in.Revision < 1) {
		return Config{}, repo.ErrInvalidArgument
	}
	cfg := in.Config
	cfg.URL = strings.TrimSpace(cfg.URL)
	if in.ClearPassword {
		cfg.Username, cfg.Password = "", ""
	}
	if in.ClearSigningSecret {
		cfg.SigningSecret = ""
	}
	if in.ID != "" {
		old, err := s.store.Get(ctx, in.ID)
		if err != nil {
			return Config{}, err
		}
		if old.Revision != in.Revision || old.Kind != in.Kind {
			return Config{}, repo.ErrConflict
		}
		var prior Config
		if err = s.open("config", old.ID, old.SealedConfig, &prior); err != nil {
			return Config{}, err
		}
		if cfg.URL == "" {
			cfg.URL = prior.URL
		}
		switch in.Kind {
		case "webhook":
			// Do not write decrypted values back into the caller's draft.
			cfg.Headers = slices.Clone(cfg.Headers)
			cfg.restoreWebhookSecrets(prior)
		case "feishu":
			if cfg.SigningSecret == "" && !in.ClearSigningSecret && prior.SigningSecret != "" {
				if cfg.URL != prior.URL {
					return Config{}, repo.ErrInvalidArgument
				}
				cfg.SigningSecret = prior.SigningSecret
			}
		case "smtp":
			if cfg.Password == "" && !in.ClearPassword && prior.Password != "" {
				if cfg.Host != prior.Host || cfg.Port != prior.Port || cfg.Username != prior.Username {
					return Config{}, repo.ErrInvalidArgument
				}
				cfg.Password = prior.Password
			}
		}
	}
	if err := validateConfig(in.Kind, cfg); err != nil {
		return Config{}, fmt.Errorf("%w: %s", repo.ErrInvalidArgument, err)
	}
	// The credential cipher stores each value in a single 64 KiB slot.
	if in.Kind == "webhook" || isRobot(in.Kind) {
		if encoded, err := json.Marshal(cfg); err != nil || len(encoded) > 64<<10 {
			return Config{}, fmt.Errorf("%w: webhook settings too large", repo.ErrInvalidArgument)
		}
	}
	return cfg, nil
}

// Only the original endpoint and the same named field may reuse a secret.
// Missing credentials after a change are rejected by validateConfig.
func (cfg *Config) restoreWebhookSecrets(prior Config) {
	if cfg.URL != prior.URL {
		return
	}
	if cfg.AuthType == "basic" && prior.AuthType == "basic" && cfg.Username == prior.Username && cfg.Password == "" {
		cfg.Password = prior.Password
	}
	if cfg.AuthType == "bearer" && prior.AuthType == "bearer" && cfg.Token == "" {
		cfg.Token = prior.Token
	}
	priorValues := make(map[string]string, len(prior.Headers))
	for _, old := range prior.Headers {
		priorValues[strings.ToLower(old.Name)] = old.Value
	}
	for i, h := range cfg.Headers {
		if h.Value == "" {
			cfg.Headers[i].Value = priorValues[strings.ToLower(h.Name)]
		}
	}
}

func (s *Service) Delete(ctx context.Context, id string, revision int64) error {
	if id == "" || revision < 1 {
		return repo.ErrInvalidArgument
	}
	return s.store.Delete(ctx, id, revision)
}

func (s *Service) History(ctx context.Context) ([]repo.ConnectorDelivery, error) {
	return s.store.History(ctx)
}

var (
	ErrRateLimit  = errors.New("connector send rate exceeded")
	ErrTestFailed = errors.New("webhook test failed")
)
