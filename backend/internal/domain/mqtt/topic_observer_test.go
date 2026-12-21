package mqtt

import (
	"context"
	"encoding/json"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

type topicSourceFixture struct {
	sourceAccessFixture
	current bool
}

func (f topicSourceFixture) MQTTTopicScopes(context.Context, []int64) ([]TopicScope, error) {
	return []TopicScope{{SourceID: "42", Prefix: "$tier0/source/42/ref/", Filters: []string{"$tier0/source/42/ref/plant/+"}, Revision: 1}}, nil
}
func (f topicSourceFixture) MQTTTopicScopeCurrent(context.Context, TopicScope) (bool, error) {
	return f.current, nil
}

func TestTopicObserverLeaseAndReadOnlyScope(t *testing.T) {
	ctx := context.Background()
	storage := &fakeOpenSessionCache{values: map[string]string{}}
	svc := &Service{cache: storage, sourceAccess: topicSourceFixture{current: true}}
	_, err := svc.CreateTopicObserver(ctx, nil)
	require.Error(t, err)
	lease, err := svc.CreateTopicObserver(ctx, []int64{42})
	require.NoError(t, err)
	auth, err := svc.Auth(ctx, lease.Username, lease.Password, lease.ClientID, "")
	require.NoError(t, err)
	require.Equal(t, true, auth["allow"])
	require.Equal(t, lease.ExpiresAt, auth["expire_at"])
	for _, pair := range [][2]string{{"wrong", lease.ClientID}, {lease.Password, "other"}} {
		auth, err = svc.Auth(ctx, lease.Username, pair[0], pair[1], "")
		require.NoError(t, err)
		require.Equal(t, false, auth["allow"])
	}
	for _, tc := range []struct {
		topic, action string
		allow         bool
	}{
		{lease.Sources[0].Filters[0], "subscribe", true},
		{lease.Sources[0].Filters[0], "publish", false},
		{"$tier0/source/42/ref/#", "subscribe", false},
		{"$tier0/source/43/ref/plant/+", "subscribe", false},
		{"$share/test/$tier0/source/42/ref/plant/+", "subscribe", false},
		{"#", "subscribe", false},
	} {
		result, err := svc.ACL(ctx, lease.Username, lease.ClientID, tc.topic, tc.action)
		require.NoError(t, err)
		require.Equal(t, tc.allow, result["allow"], tc.topic)
	}
	svc.sourceAccess = topicSourceFixture{current: false}
	denied, err := svc.ACL(ctx, lease.Username, lease.ClientID, lease.Sources[0].Filters[0], "subscribe")
	require.NoError(t, err)
	require.Equal(t, false, denied["allow"])
	key := "mqtt:topic-observer:" + strings.TrimPrefix(lease.Username, topicObserverPrefix)
	var session topicLeaseSession
	require.NoError(t, json.Unmarshal([]byte(storage.values[key]), &session))
	session.ExpiresAt = time.Now().Unix() - 1
	data, _ := json.Marshal(session)
	storage.values[key] = string(data)
	auth, err = svc.Auth(ctx, lease.Username, lease.Password, lease.ClientID, "")
	require.NoError(t, err)
	require.Equal(t, false, auth["allow"])
}

func TestScopedTopicObserverReadOnlyAndClientIDSuffix(t *testing.T) {
	ctx := context.Background()
	storage := &fakeOpenSessionCache{values: map[string]string{}}
	svc := &Service{cache: storage}

	// Wildcards and reserved topics must be stripped when issuing exact topic leases.
	lease, err := svc.CreateScopedTopicObserver(ctx, []string{"metric/demo", "#", "a/+", "$SYS/broker", "$tier0/source/1/x"}, 5*time.Minute, true)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(lease.Username, topicObserverPrefix))

	// Base clientId and random-suffixed clientId both authenticate when allowClientIDSuffix=true.
	for _, cid := range []string{lease.ClientID, lease.ClientID + "-abc12345"} {
		auth, err := svc.Auth(ctx, lease.Username, lease.Password, cid, "")
		require.NoError(t, err)
		require.Equal(t, true, auth["allow"], cid)
	}
	// Unrelated clientId or wrong password must fail.
	auth, err := svc.Auth(ctx, lease.Username, lease.Password, "other-client", "")
	require.NoError(t, err)
	require.Equal(t, false, auth["allow"])
	auth, err = svc.Auth(ctx, lease.Username, "wrong-password", lease.ClientID, "")
	require.NoError(t, err)
	require.Equal(t, false, auth["allow"])

	// Subscribe-only on exact topic; publish and any other/wildcard topic denied.
	for _, tc := range []struct {
		topic, action string
		allow         bool
	}{
		{"metric/demo", "subscribe", true},
		{"metric/demo", "publish", false},
		{"metric/other", "subscribe", false},
		{"#", "subscribe", false},
		{"metric/+", "subscribe", false},
		{"$SYS/broker", "subscribe", false},
		{"$tier0/source/1/x", "subscribe", false},
	} {
		res, err := svc.ACL(ctx, lease.Username, lease.ClientID+"-abc12345", tc.topic, tc.action)
		require.NoError(t, err)
		require.Equal(t, tc.allow, res["allow"], "%s %s", tc.action, tc.topic)
	}
}

func TestLocalBrokerCollectorLease(t *testing.T) {
	ctx := context.Background()
	svc := &Service{cache: &fakeOpenSessionCache{values: map[string]string{}}}
	prev := defaultTopicService.Swap(svc)
	t.Cleanup(func() { defaultTopicService.Store(prev) })
	for _, topic := range []string{"$SYS/#", "$tier0/source/123/#", "fleet/v1/#"} {
		_, err := CreateLocalBrokerObserver(ctx, []string{topic})
		require.Error(t, err)
	}
	lease, err := CreateLocalBrokerObserver(ctx, []string{"factory/+/temp"})
	require.NoError(t, err)
	for _, tc := range []struct {
		topic, action string
		allowed       bool
	}{
		{"factory/+/temp", "subscribe", true}, {"#", "subscribe", false}, {"factory/1/temp", "publish", false},
	} {
		result, err := svc.ACL(ctx, lease.Username, lease.ClientID, tc.topic, tc.action)
		require.NoError(t, err)
		require.Equal(t, tc.allowed, result["allow"])
	}
}

func TestLocalBrokerStreamPublisherExactGrant(t *testing.T) {
	ctx := context.Background()
	svc := &Service{cache: &fakeOpenSessionCache{values: map[string]string{}}}
	prev := defaultTopicService.Swap(svc)
	t.Cleanup(func() { defaultTopicService.Store(prev) })

	for _, invalid := range []string{"", "#", "plant/+", "$SYS/status", "$tier0/source/1", "$share/g/a", "fleet/v1", "fleet/v1/cmd", "a\x00b", "\xff", strings.Repeat("a", 65536)} {
		_, err := CreateLocalBrokerPublisher(ctx, invalid)
		require.Error(t, err)
	}
	const topic = "plant/温度"
	lease, err := CreateLocalBrokerPublisher(ctx, topic)
	require.NoError(t, err)
	for _, tc := range []struct {
		password, clientID string
		allowed            bool
	}{
		{lease.Password, lease.ClientID, true},
		{"wrong", lease.ClientID, false},
		{lease.Password, lease.ClientID + "-other", false},
	} {
		result, err := svc.Auth(ctx, lease.Username, tc.password, tc.clientID, "")
		require.NoError(t, err)
		require.Equal(t, tc.allowed, result["allow"])
		require.Equal(t, false, result["is_superuser"])
	}
	for _, tc := range []struct {
		topic, action string
		allowed       bool
	}{
		{topic, "publish", true},
		{topic, "subscribe", false},
		{topic + "/other", "publish", false},
		{"#", "subscribe", false},
		{"$SYS/cmd", "publish", false},
	} {
		result, err := svc.ACL(ctx, lease.Username, lease.ClientID, tc.topic, tc.action)
		require.NoError(t, err)
		require.Equal(t, tc.allowed, result["allow"])
	}
}
