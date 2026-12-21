// 验证节点范围、时间与操作类型在计数和分页前同时生效。
package cluster

import (
	"context"
	"testing"
	"time"

	auditdomain "backend/internal/domain/audit"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestFleetAuditFilteredPages(t *testing.T) {
	_, s := newTestCluster(t)
	ctx := context.Background()
	s.audit = auditdomain.New(ctx)
	db := repo.GetCommonConn(ctx)
	now := time.Now().UTC().Truncate(time.Second)
	for _, node := range []string{"fn_first", "fn_second"} {
		require.NoError(t, db.Exec("INSERT INTO fleet_node(fleet_node_id,name) VALUES (?,?)", node, node).Error)
		for i, kind := range []string{"Create", "Update", "Update", "Update"} {
			require.NoError(t, repo.NewAuditRepo(ctx).InsertAuditLog(ctx, repo.AuditLog{
				ResType: auditdomain.ResTypeFleet, ResID: node, BusinessType: kind, Code: 200, CreatedTime: now.Add(time.Duration(i) * time.Minute),
			}))
		}
	}
	req := FleetAuditRequest{NodeID: "fn_first", Page: 2, Size: 1, BusinessType: "Update", StartTime: now.Format(time.RFC3339), EndTime: now.Add(2 * time.Minute).Format(time.RFC3339)}
	raw, err := s.FleetAudit(ctx, "nodesAuditList", req)
	require.NoError(t, err)
	page := raw.(map[string]any)
	require.EqualValues(t, 2, page["total"])
	rows := page["data"].([]repo.AuditLog)
	require.Len(t, rows, 1)
	require.Equal(t, req.NodeID, rows[0].ResID)
	require.Equal(t, "Update", rows[0].BusinessType)
	require.True(t, now.Add(time.Minute).Equal(rows[0].CreatedTime))
	_, err = s.FleetAudit(ctx, "nodesAuditGet", FleetAuditRequest{NodeID: "fn_second", AuditID: rows[0].ID})
	require.ErrorIs(t, err, repo.ErrNotFound)
	req.EndTime = now.Add(-time.Second).Format(time.RFC3339)
	_, err = s.FleetAudit(ctx, "nodesAuditList", req)
	require.ErrorIs(t, err, ErrInvalid)
}
