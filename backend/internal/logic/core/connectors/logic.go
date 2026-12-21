package connectors

import (
	"context"
	"errors"
	"strconv"

	"backend/internal/contextx"
	"backend/internal/domain/connector"
	"backend/internal/domain/sourcestream"
	"backend/internal/httpx"
	"backend/internal/logic/logicx"
	"backend/internal/svc"
	"backend/internal/types"
	"github.com/google/uuid"
)

type Logic struct {
	ctx     context.Context
	service *connector.Service
}

func New(ctx context.Context, s *svc.ServiceContext) *Logic { return &Logic{ctx, s.App.Connectors} }

func result(data any, err error) (*types.Envelope, error) {
	switch {
	case err == nil:
		return httpx.Envelope(data), nil
	case errors.Is(err, connector.ErrRateLimit):
		return nil, httpx.NewHTTPError(429, err.Error())
	case errors.Is(err, sourcestream.ErrCredentialKey), errors.Is(err, sourcestream.ErrCredential):
		return nil, httpx.NewHTTPError(503, "Connector credentials unavailable. Check SOURCE_CREDENTIAL_KEY.")
	default:
		return nil, logicx.Error(err)
	}
}

func (l *Logic) ConnectorList() (*types.Envelope, error)        { return result(l.service.List(l.ctx)) }
func (l *Logic) ConnectorOptions() (*types.Envelope, error)     { return result(l.service.Options(l.ctx)) }
func (l *Logic) OpenConnectorOptions() (*types.Envelope, error) { return l.ConnectorOptions() }
func (l *Logic) ConnectorHistory() (*types.Envelope, error)     { return result(l.service.History(l.ctx)) }
func (l *Logic) ConnectorDelete(req *types.ConnectorRef) (*types.Envelope, error) {
	return result(struct{}{}, l.service.Delete(l.ctx, req.Id, req.Revision))
}

func saveInput(req *types.ConnectorSaveReq) connector.SaveInput {
	c := req.Config
	cfg := connector.Config{
		URL: c.Url, SigningSecret: c.SigningSecret, Host: c.Host, Port: c.Port, Username: c.Username,
		Password: c.Password, From: c.From, To: c.To, Method: c.Method, AuthType: c.AuthType, Token: c.Token, BodyTemplate: c.BodyTemplate,
		TitleTemplate: c.TitleTemplate, MessageTemplate: c.MessageTemplate, MessageFormat: c.MessageFormat,
		DetailURL: c.DetailUrl, MentionUsers: c.MentionUsers, MentionMobiles: c.MentionMobiles, SenderName: c.SenderName,
	}
	for _, h := range c.Headers {
		cfg.Headers = append(cfg.Headers, connector.Header{Name: h.Name, Value: h.Value})
	}
	return connector.SaveInput{
		Option:  connector.Option{ID: req.Id, Revision: req.Revision, Name: req.Name, Kind: req.Kind},
		Enabled: req.Enabled, ClearPassword: req.ClearPassword, ClearSigningSecret: req.ClearSigningSecret, Config: cfg,
	}
}

func (l *Logic) ConnectorSave(req *types.ConnectorSaveReq) (*types.Envelope, error) {
	return result(l.service.Save(l.ctx, saveInput(req)))
}

func (l *Logic) ConnectorTest(req *types.ConnectorTestReq) (*types.Envelope, error) {
	actor := logicx.UserID(l.ctx)
	if actor <= 0 {
		return nil, httpx.NewHTTPError(401, "authentication required")
	}
	if req.Draft != nil {
		if req.Id != "" || req.Revision != 0 {
			return nil, httpx.NewHTTPError(400, "invalid connector test request")
		}
		err := l.service.TestWebhook(l.ctx, saveInput(req.Draft), strconv.FormatInt(actor, 10))
		if errors.Is(err, connector.ErrTestFailed) {
			return nil, httpx.NewHTTPError(502, err.Error())
		}
		return result(map[string]bool{"success": true}, err)
	}
	id, err := l.service.Send(l.ctx, connector.SendInput{
		ID: req.Id, Revision: req.Revision, Message: connector.TestMessage(),
		IdempotencyKey: uuid.NewString(), Source: "test", Actor: strconv.FormatInt(actor, 10),
	})
	return result(map[string]string{"deliveryId": id}, err)
}

func (l *Logic) ConnectorSend(req *types.ConnectorSendReq) (*types.Envelope, error) {
	return l.send(req, "manual", logicx.UserID(l.ctx))
}

func (l *Logic) OpenConnectorSend(req *types.ConnectorSendReq) (*types.Envelope, error) {
	subject, _ := contextx.SubjectFrom(l.ctx)
	return l.send(req, "api", subject.APIKeyID)
}

func (l *Logic) send(req *types.ConnectorSendReq, source string, actor int64) (*types.Envelope, error) {
	if actor <= 0 {
		return nil, httpx.NewHTTPError(401, "authentication required")
	}
	id, err := l.service.Send(l.ctx, connector.SendInput{ID: req.Id, Revision: req.Revision, Message: connector.Message{Title: req.Title, Content: req.Content}, IdempotencyKey: req.IdempotencyKey, Source: source, Actor: strconv.FormatInt(actor, 10)})
	return result(map[string]string{"deliveryId": id}, err)
}
