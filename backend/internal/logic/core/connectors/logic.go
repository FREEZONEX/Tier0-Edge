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

func (l *Logic) ConnectorSave(req *types.ConnectorSaveReq) (*types.Envelope, error) {
	c := req.Config
	return result(l.service.Save(l.ctx, connector.SaveInput{
		Option:  connector.Option{ID: req.Id, Revision: req.Revision, Name: req.Name, Kind: req.Kind},
		Enabled: req.Enabled, ClearPassword: req.ClearPassword, ClearSigningSecret: req.ClearSigningSecret,
		Config: connector.Config{URL: c.Url, SigningSecret: c.SigningSecret, Host: c.Host, Port: c.Port, Username: c.Username, Password: c.Password, From: c.From, To: c.To},
	}))
}

func (l *Logic) ConnectorTest(req *types.ConnectorRef) (*types.Envelope, error) {
	return l.send(&types.ConnectorSendReq{Id: req.Id, Revision: req.Revision, Title: "Tier0", Content: "Connector test", IdempotencyKey: uuid.NewString()}, "test", logicx.UserID(l.ctx))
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
