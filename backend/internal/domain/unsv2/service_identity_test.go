// 验证写入回执按真实主体隔离，工作负载不依赖人员，历史回执身份保持兼容。
package unsv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"backend/internal/contextx"
	"backend/internal/repo"
	assert "github.com/stretchr/testify/require"
)

func TestRequestIdentityWorkloads(t *testing.T) {
	for _, subject := range []contextx.Subject{
		{AuthType: "apiKey", APIKeyID: 11, KeyType: "service"},
		{AuthType: "apiKey", APIKeyID: 12, KeyType: "app", APIKeyUsageType: repo.APIKeyUsageAppData, APIKeyAppID: "orders"},
	} {
		ctx := contextx.WithSubject(context.Background(), subject)
		first, err := requestIdentity(ctx, "one-write")
		assert.NoError(t, err)
		again, err := requestIdentity(ctx, "one-write")
		assert.NoError(t, err)
		assert.Equal(t, first, again)
		subject.APIKeyID++
		other, err := requestIdentity(contextx.WithSubject(ctx, subject), "one-write")
		assert.NoError(t, err)
		assert.NotEqual(t, first, other, "不同 Key 的幂等回执必须隔离")
	}
	legacy := contextx.Subject{UserID: 7, AuthType: "apiKey", APIKeyID: 20, KeyType: "personal", MCPGrantID: "grant"}
	got, err := requestIdentity(contextx.WithSubject(context.Background(), legacy), "one-write")
	assert.NoError(t, err)
	expected := sha256.Sum256([]byte("7/20/one-write/mcp/grant"))
	assert.Equal(t, hex.EncodeToString(expected[:]), got)
}

func TestRequestIdentityRejectsMissingPrincipal(t *testing.T) {
	for _, subject := range []contextx.Subject{
		{},
		{AuthType: "session"},
		{AuthType: "apiKey", APIKeyID: 11, KeyType: "personal"},
		{AuthType: "apiKey", APIKeyID: 11, KeyType: "agent"},
		{AuthType: "apiKey", KeyType: "service"},
		{AuthType: "apiKey", APIKeyID: 11, KeyType: "app"},
	} {
		_, err := requestIdentity(contextx.WithSubject(context.Background(), subject), "one-write")
		assert.Error(t, err, "%+v", subject)
	}
}

func TestFleetRuntimeWorkloadIdentity(t *testing.T) {
	nativeEdgeTestProduct(t)
	actor := contextx.Subject{AuthType: "apiKey", APIKeyID: 11, KeyType: "service", APIKeyPermission: "read_only", ResourceKeys: map[string]struct{}{"uns.read": {}, "system.manage": {}}}
	request := FleetRuntimeRequest{NodeID: "registered-edge", Operation: "catalog", Data: []byte(`{}`)}
	packet, err := PrepareFleetRuntime(contextx.WithSubject(context.Background(), actor), request)
	assert.NoError(t, err)
	assert.Equal(t, "0/11/", packet.Actor)
	assert.Equal(t, []string{"uns.read"}, packet.Permissions)
	delete(actor.ResourceKeys, "uns.read")
	_, err = PrepareFleetRuntime(contextx.WithSubject(context.Background(), actor), request)
	assert.Error(t, err)

	request.Operation = "sourceSubscriptionExchange"
	_, err = PrepareFleetRuntime(contextx.WithSubject(context.Background(), actor), request)
	assert.Error(t, err)
	actor.APIKeyPermission = "full_access"
	actor.ResourceKeys["uns.source"] = struct{}{}
	packet, err = PrepareFleetRuntime(contextx.WithSubject(context.Background(), actor), request)
	assert.NoError(t, err)
	assert.Equal(t, "0/11/", packet.Actor)
	assert.Equal(t, []string{"uns.source"}, packet.Permissions)
}
