// Package connector owns named outbound destinations. A sender cannot set
// endpoint, headers, credentials or recipients in a delivery request.
package connector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	transport func(context.Context, string, Config, string, string) error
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
	if in.Name == "" || common.ExceedNameLimit(in.Name) || strings.ContainsAny(in.Name, "\x00\r\n") ||
		(in.ID == "" && in.Revision != 0) || (in.ID != "" && in.Revision < 1) {
		return Option{}, repo.ErrInvalidArgument
	}
	cfg := in.Config
	cfg.URL = strings.TrimSpace(cfg.URL)
	if in.ClearPassword {
		cfg.Username, cfg.Password = "", ""
	}
	if in.ClearSigningSecret {
		cfg.SigningSecret = ""
	}
	if in.ID == "" {
		in.ID = uuid.NewString()
	} else {
		old, err := s.store.Get(ctx, in.ID)
		if err != nil {
			return Option{}, err
		}
		if old.Revision != in.Revision || old.Kind != in.Kind {
			return Option{}, repo.ErrConflict
		}
		var prior Config
		if err = s.open("config", old.ID, old.SealedConfig, &prior); err != nil {
			return Option{}, err
		}
		if cfg.URL == "" {
			cfg.URL = prior.URL
		}
		if cfg.SigningSecret == "" && !in.ClearSigningSecret && prior.SigningSecret != "" {
			if cfg.URL != prior.URL {
				return Option{}, repo.ErrInvalidArgument
			}
			cfg.SigningSecret = prior.SigningSecret
		}
		if cfg.Password == "" && !in.ClearPassword && prior.Password != "" {
			if cfg.Host != prior.Host || cfg.Port != prior.Port || cfg.Username != prior.Username {
				return Option{}, repo.ErrInvalidArgument
			}
			cfg.Password = prior.Password
		}
	}
	if in.Kind != "feishu" && cfg.SigningSecret != "" || in.Kind == "smtp" && cfg.URL != "" ||
		in.Kind != "smtp" && (cfg.Host != "" || cfg.Port != 0 || cfg.Username != "" || cfg.Password != "" || cfg.From != "" || cfg.To != "") {
		return Option{}, repo.ErrInvalidArgument
	}
	if err := validateConfig(in.Kind, cfg); err != nil {
		return Option{}, fmt.Errorf("%w: %s", repo.ErrInvalidArgument, err)
	}
	sealed, err := s.seal("config", in.ID, cfg)
	if err != nil {
		return Option{}, err
	}
	row := repo.Connector{ID: in.ID, Revision: in.Revision + 1, Name: in.Name, Kind: in.Kind, Enabled: in.Enabled, SealedConfig: sealed}
	return option(row), s.store.Save(ctx, row)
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

var ErrRateLimit = errors.New("connector send rate exceeded")
