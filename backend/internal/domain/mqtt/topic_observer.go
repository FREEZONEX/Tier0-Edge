package mqtt

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"backend/internal/infra/cache"
	"backend/internal/repo"
)

const topicObserverTTL = time.Minute
const topicObserverPrefix = "topic-observer:"
const streamPublisherPrefix = "stream-publisher:"

type TopicScope struct {
	SourceID string   `json:"sourceID"`
	Prefix   string   `json:"prefix"`
	Filters  []string `json:"filters"`
	Revision int64    `json:"revision"`
}

type topicSourceAccess interface {
	MQTTTopicScopes(context.Context, []int64) ([]TopicScope, error)
	MQTTTopicScopeCurrent(context.Context, TopicScope) (bool, error)
}

type TopicObserver struct {
	Username  string       `json:"username"`
	Password  string       `json:"password"`
	ClientID  string       `json:"clientId"`
	ExpiresAt int64        `json:"expiresAt"`
	Sources   []TopicScope `json:"sources"`
}

type topicLeaseSession struct {
	PublishTopic        string       `json:"publishTopic,omitempty"`
	ClientID            string       `json:"clientId"`
	PasswordHash        [32]byte     `json:"passwordHash"`
	ExpiresAt           int64        `json:"expiresAt"`
	Sources             []TopicScope `json:"sources,omitempty"`
	LocalBrokerFilters  []string     `json:"localBrokerFilters,omitempty"`
	ExactTopicMode      bool         `json:"exactTopicMode,omitempty"`
	ExactTopics         []string     `json:"exactTopics,omitempty"`
	AllowClientIDSuffix bool         `json:"allowClientIdSuffix,omitempty"`
}

const (
	defaultScopedObserverTTL = 30 * time.Minute
	maxScopedObserverTTL     = 24 * time.Hour
)

// CreateScopedTopicObserver issues short-lived subscribe-only credentials via the
// active default MQTT service, scoped strictly to the exact non-wildcard topics.
func CreateScopedTopicObserver(ctx context.Context, topics []string, ttl time.Duration, allowClientIDSuffix bool) (*TopicObserver, error) {
	svc := defaultTopicService.Load()
	if svc == nil {
		return nil, errors.New("topic observation unavailable")
	}
	return svc.CreateScopedTopicObserver(ctx, topics, ttl, allowClientIDSuffix)
}

// CreateScopedTopicObserver issues short-lived, subscribe-only MQTT credentials
// restricted strictly to the exact topics provided (never wildcards, publish, or
// reserved broker/source namespaces).
func (s *Service) CreateScopedTopicObserver(ctx context.Context, topics []string, ttl time.Duration, allowClientIDSuffix bool) (*TopicObserver, error) {
	return s.issueTopicLease(ctx, topicLeaseSession{ExactTopicMode: true, ExactTopics: normalizeExactObserverTopics(topics), AllowClientIDSuffix: allowClientIDSuffix}, ttl)
}

// LocalBrokerTopic permits ordinary MQTT data, excluding broker control, private
// Source namespaces, and Fleet management traffic.
func LocalBrokerTopic(topic string) bool {
	return topic != "" && !strings.HasPrefix(topic, "$") && topic != "fleet/v1" && !strings.HasPrefix(topic, "fleet/v1/")
}

// Used only by the in-process collector. Scope each independent connection to
// the exact SUBSCRIBE filters it will send (which can themselves be wildcards).
func CreateLocalBrokerObserver(ctx context.Context, filters []string) (*TopicObserver, error) {
	for _, filter := range filters {
		if !LocalBrokerTopic(filter) {
			return nil, repo.ErrInvalidArgument
		}
	}
	return defaultTopicService.Load().issueTopicLease(ctx, topicLeaseSession{ExactTopicMode: true, LocalBrokerFilters: filters}, defaultScopedObserverTTL)
}

// LocalBrokerPublishTopic accepts an exact, ordinary MQTT business topic.
func LocalBrokerPublishTopic(topic string) bool {
	return LocalBrokerTopic(topic) && len(topic) <= 65535 && utf8.ValidString(topic) && !strings.ContainsAny(topic, "+#\x00")
}

// CreateLocalBrokerPublisher is used only by the Stream runtime after resolving a frozen publish target.
func CreateLocalBrokerPublisher(ctx context.Context, topic string) (*TopicObserver, error) {
	if !LocalBrokerPublishTopic(topic) {
		return nil, repo.ErrInvalidArgument
	}
	return defaultTopicService.Load().issueTopicLease(ctx, topicLeaseSession{PublishTopic: topic}, time.Minute)
}

func (s *Service) issueTopicLease(ctx context.Context, session topicLeaseSession, ttl time.Duration) (*TopicObserver, error) {
	if err := s.requireManagedMQTT(); err != nil {
		return nil, err
	}
	if s.cache == nil {
		return nil, errors.New("MQTT topic credentials unavailable")
	}
	if ttl <= 0 {
		ttl = defaultScopedObserverTTL
	}
	if ttl > maxScopedObserverTTL {
		ttl = maxScopedObserverTTL
	}
	random := make([]byte, 48)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	id, password := hex.EncodeToString(random[:16]), hex.EncodeToString(random[16:])
	expiresAt := time.Now().Add(ttl).Unix()
	prefix := topicObserverPrefix
	if session.PublishTopic != "" {
		prefix = streamPublisherPrefix
	}
	result := &TopicObserver{
		Username:  prefix + id,
		Password:  password,
		ClientID:  strings.TrimSuffix(prefix, ":") + "-" + id,
		Sources:   session.Sources,
		ExpiresAt: expiresAt,
	}
	session.ClientID = result.ClientID
	session.PasswordHash = sha256.Sum256([]byte(password))
	session.ExpiresAt = expiresAt
	body, err := json.Marshal(session)
	if err != nil {
		return nil, err
	}
	if err := s.cache.SetString(ctx, "mqtt:"+result.Username, string(body), ttl); err != nil {
		return nil, err
	}
	return result, nil
}

func isAllowedExactObserverTopic(topic string) bool {
	if topic == "" || strings.ContainsAny(topic, "#+") {
		return false
	}
	if strings.HasPrefix(topic, "$SYS/") || strings.HasPrefix(topic, "$share/") || strings.HasPrefix(topic, "$queue/") || reservedSourceTopic(topic) {
		return false
	}
	return true
}

func normalizeExactObserverTopics(topics []string) []string {
	seen := make(map[string]struct{}, len(topics))
	out := make([]string, 0, len(topics))
	for _, raw := range topics {
		topic := strings.TrimSpace(raw)
		if !isAllowedExactObserverTopic(topic) {
			continue
		}
		if _, exists := seen[topic]; exists {
			continue
		}
		seen[topic] = struct{}{}
		out = append(out, topic)
	}
	return out
}

func leaseClientIDMatches(session *topicLeaseSession, clientID string) bool {
	if session == nil || clientID == "" {
		return false
	}
	if clientID == session.ClientID {
		return true
	}
	if session.AllowClientIDSuffix && strings.HasPrefix(clientID, session.ClientID+"-") && len(clientID) > len(session.ClientID)+1 {
		return true
	}
	return false
}

// Browser observers have only exact Source subscription filters, no publish rights
// and no persistent device credential. EMQX disconnects them when the lease expires.
func (s *Service) CreateTopicObserver(ctx context.Context, ids []int64) (*TopicObserver, error) {
	if err := s.requireManagedMQTT(); err != nil {
		return nil, err
	}
	access, ok := s.sourceAccess.(topicSourceAccess)
	if !ok || s.cache == nil {
		return nil, errors.New("topic observation unavailable")
	}
	if len(ids) == 0 || len(ids) > 2000 {
		return nil, repo.ErrInvalidArgument
	}
	scopes, err := access.MQTTTopicScopes(ctx, ids)
	if err != nil {
		return nil, err
	}
	if len(scopes) == 0 {
		return &TopicObserver{Sources: []TopicScope{}}, nil
	}
	return s.issueTopicLease(ctx, topicLeaseSession{Sources: scopes}, topicObserverTTL)
}

func (s *Service) readTopicLease(ctx context.Context, username, clientID string) (*topicLeaseSession, error) {
	kind, id, ok := strings.Cut(username, ":")
	if !ok || (kind+":" != topicObserverPrefix && kind+":" != streamPublisherPrefix) {
		return nil, nil
	}
	expectedClientID := kind + "-" + id
	if s.cache == nil || len(id) != 32 || (clientID != expectedClientID && !strings.HasPrefix(clientID, expectedClientID+"-")) {
		return nil, nil
	}
	body, err := s.cache.GetString(ctx, "mqtt:"+username)
	if errors.Is(err, cache.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var session topicLeaseSession
	if json.Unmarshal([]byte(body), &session) != nil || !leaseClientIDMatches(&session, clientID) || session.ExpiresAt <= time.Now().Unix() {
		return nil, nil
	}
	return &session, nil
}

func (s *Service) authenticateTopicLease(ctx context.Context, username, password, clientID string) (map[string]any, error) {
	session, err := s.readTopicLease(ctx, username, clientID)
	response := map[string]any{"allow": false, "result": "deny", "is_superuser": false}
	if err != nil || session == nil {
		return response, err
	}
	digest := sha256.Sum256([]byte(password))
	if subtle.ConstantTimeCompare(digest[:], session.PasswordHash[:]) != 1 {
		return response, nil
	}
	response["allow"], response["result"], response["expire_at"] = true, "allow", session.ExpiresAt
	return response, nil
}

func (s *Service) authorizeTopicLease(ctx context.Context, username, clientID, topic, action string) (bool, error) {
	if strings.HasPrefix(username, streamPublisherPrefix) {
		if action != "publish" || !LocalBrokerPublishTopic(topic) {
			return false, nil
		}
		session, err := s.readTopicLease(ctx, username, clientID)
		return session != nil && session.PublishTopic == topic, err
	}
	if action != "subscribe" {
		return false, nil
	}
	session, err := s.readTopicLease(ctx, username, clientID)
	if err != nil || session == nil {
		return false, err
	}
	if len(session.LocalBrokerFilters) > 0 {
		return LocalBrokerTopic(topic) && slices.Contains(session.LocalBrokerFilters, topic), nil
	}
	if session.ExactTopicMode {
		if !isAllowedExactObserverTopic(topic) {
			return false, nil
		}
		for _, allowed := range session.ExactTopics {
			if topic == allowed {
				return true, nil
			}
		}
		return false, nil
	}
	access, ok := s.sourceAccess.(topicSourceAccess)
	if !ok {
		return false, nil
	}
	for _, scope := range session.Sources {
		for _, filter := range scope.Filters {
			if topic == filter {
				return access.MQTTTopicScopeCurrent(ctx, scope)
			}
		}
	}
	return false, nil
}
