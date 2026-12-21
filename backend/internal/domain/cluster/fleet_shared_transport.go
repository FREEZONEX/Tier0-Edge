package cluster

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func (s *Service) fleetPeerToken(ctx context.Context, base, node, scope, resource, grant string, revision int64) (string, string, error) {
	return s.exchangeFleetPeerToken(ctx, base, node, scope, resource, grant, revision, true)
}

func (s *Service) exchangeFleetPeerToken(ctx context.Context, base, node, scope, resource, grant string, revision int64, useCache bool) (string, string, error) {
	cacheKey := base + "/" + node + "/" + scope + "/" + resource + "/" + grant + "/" + strconv.FormatInt(revision, 10)
	if err := ctx.Err(); err != nil {
		return "", cacheKey, err
	}
	proof := FleetExchangeProof{ConsumerID: grant, NodeID: node, Scope: scope, ResourceID: resource}
	if !useCache {
		// Verification must perform its own exchange even during a refresh.
		token, err := s.requestFleetPeerToken(ctx, base, cacheKey, proof)
		return token, cacheKey, err
	}
	if token := s.cachedFleetPeerToken(cacheKey); token != "" {
		return token, cacheKey, nil
	}
	// Concurrent pages hit the same expiry. Share one proof exchange for
	// the exact registration and grant, without blocking unrelated grants.
	refresh := s.fleetTokenRefresh.DoChan(cacheKey, func() (any, error) {
		if token := s.cachedFleetPeerToken(cacheKey); token != "" {
			return token, nil
		}
		return s.requestFleetPeerToken(ctx, base, cacheKey, proof)
	})
	select {
	case <-ctx.Done():
		return "", cacheKey, ctx.Err()
	case result := <-refresh:
		if result.Err != nil {
			return "", cacheKey, result.Err
		}
		return result.Val.(string), cacheKey, nil
	}
}

func (s *Service) cachedFleetPeerToken(cacheKey string) string {
	s.mu.Lock()
	cached := s.fleetTokens[cacheKey]
	s.mu.Unlock()
	if cached.ExpiresAt > time.Now().Add(15*time.Second).UnixMilli() {
		return cached.Token
	}
	return ""
}

func (s *Service) requestFleetPeerToken(ctx context.Context, base, cacheKey string, proof FleetExchangeProof) (string, error) {
	proof.Timestamp, proof.Nonce = time.Now().UnixMilli(), uuid.NewString()
	raw, err := s.exchangeFleetProof(ctx, base, proof)
	if err != nil {
		return "", err
	}
	var token struct {
		Token     string `json:"token"`
		ExpiresAt int64  `json:"expiresAt"`
	}
	if json.Unmarshal(raw, &token) != nil || token.Token == "" {
		return "", ErrUnauthorized
	}
	s.mu.Lock()
	if s.fleetTokens == nil || len(s.fleetTokens) > 1000 {
		s.fleetTokens = map[string]cachedFleetToken{}
	}
	s.fleetTokens[cacheKey] = cachedFleetToken{Token: token.Token, ExpiresAt: token.ExpiresAt}
	s.mu.Unlock()
	return token.Token, nil
}

func (s *Service) runFleetSharedWorker(ctx context.Context, work func(context.Context), interval time.Duration) {
	s.runFleetWorker(ctx, work, interval, 20*time.Second)
}

func (s *Service) runFleetWorker(ctx context.Context, work func(context.Context), interval, timeout time.Duration) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			workCtx, cancel := context.WithTimeout(ctx, timeout)
			work(workCtx)
			cancel()
		}
	}
}

func (s *Service) exchangeFleetProof(ctx context.Context, base string, proof FleetExchangeProof) (json.RawMessage, error) {
	s.mu.Lock()
	identity, err := s.fleetIdentity()
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	key, err := base64.RawURLEncoding.DecodeString(identity.PrivateKey)
	if err != nil || len(key) != ed25519.PrivateKeySize {
		return nil, ErrUnauthorized
	}
	signed := ed25519.Sign(ed25519.PrivateKey(key), proof.SigningBytes())
	body, _ := json.Marshal(FleetExchangeRequest{Proof: proof, Signature: base64.RawURLEncoding.EncodeToString(signed)})
	return s.fleetHTTP(ctx, strings.TrimRight(base, "/")+"/api/node/v1/fleet/execution/tokens/exchange", "", body)
}
