package mqtt

import (
	"backend/internal/secrets"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type brokerUnavailable struct{}

func (brokerUnavailable) Error() string   { return "mqttAuth.brokerUnavailable" }
func (brokerUnavailable) HTTPStatus() int { return http.StatusServiceUnavailable }

type BrokerSession struct {
	ClientID    string `json:"clientId"`
	Username    string `json:"username"`
	IP          string `json:"ip"`
	ConnectedAt string `json:"connectedAt"`
}
type BrokerSessionPage struct {
	List    []BrokerSession `json:"list"`
	Total   *int            `json:"total,omitempty"`
	HasNext bool            `json:"hasNext"`
	Page    int             `json:"page"`
	Size    int             `json:"size"`
}

func (s *Service) brokerRequest(ctx context.Context, method, path string) (*http.Response, error) {
	if err := s.requireManagedMQTT(); err != nil {
		return nil, err
	}
	if s.emqxURL == "" || s.httpClient == nil {
		return nil, brokerUnavailable{}
	}
	req, err := http.NewRequestWithContext(ctx, method, s.emqxURL+path, nil)
	if err != nil {
		return nil, brokerUnavailable{}
	}
	key, secret := secrets.EMQXAPIKey()
	if key == "" || secret == "" {
		return nil, brokerUnavailable{}
	}
	req.SetBasicAuth(key, secret)
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, brokerUnavailable{}
	}
	return resp, nil
}

// 在线连接以 Broker 的真实 Client ID 为单位，不从凭据表的历史连接状态推断。
func (s *Service) ListSessions(ctx context.Context, page, size int, keyword string) (*BrokerSessionPage, error) {
	if page < 1 || size < 1 || size > 100 || len(keyword) > 1024 {
		return nil, ErrInvalid
	}
	q := url.Values{"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(size)}, "conn_state": {"connected"}}
	if keyword != "" {
		q.Set("like_clientid", keyword)
	}
	resp, err := s.brokerRequest(ctx, http.MethodGet, "/api/v5/clients?"+q.Encode())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, brokerUnavailable{}
	}
	var body struct {
		Data []struct {
			ClientID    string `json:"clientid"`
			Username    string `json:"username"`
			IP          string `json:"ip_address"`
			ConnectedAt string `json:"connected_at"`
		} `json:"data"`
		Meta struct {
			Count   *int  `json:"count"`
			HasNext *bool `json:"hasnext"`
		} `json:"meta"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body) != nil || body.Data == nil || body.Meta.HasNext == nil {
		return nil, brokerUnavailable{}
	}
	result := &BrokerSessionPage{List: make([]BrokerSession, 0, len(body.Data)), Total: body.Meta.Count, HasNext: *body.Meta.HasNext, Page: page, Size: size}
	for _, item := range body.Data {
		result.List = append(result.List, BrokerSession{ClientID: item.ClientID, Username: item.Username, IP: item.IP, ConnectedAt: item.ConnectedAt})
	}
	return result, nil
}

func (s *Service) DisconnectSession(ctx context.Context, clientID string) error {
	if strings.TrimSpace(clientID) == "" || len(clientID) > 65535 {
		return ErrInvalid
	}
	resp, err := s.brokerRequest(ctx, http.MethodDelete, "/api/v5/clients/"+url.PathEscape(clientID))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return brokerUnavailable{}
	}
	return nil
}
