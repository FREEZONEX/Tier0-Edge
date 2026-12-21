package bootstrap

import (
	"testing"

	domainiam "backend/internal/domain/iam"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestUserJobAuditName(t *testing.T) {
	require.Equal(t, "User export (all)", userJobAuditName(repo.AsyncJob{JobType: domainiam.UserExportJobType, RequestJSON: []byte(`{"scope":"all"}`)}))
	require.Equal(t, "User export (filtered)", userJobAuditName(repo.AsyncJob{JobType: domainiam.UserExportJobType, RequestJSON: []byte(`{}`)}))
	require.Equal(t, "User export (selected)", userJobAuditName(repo.AsyncJob{JobType: domainiam.UserExportJobType, RequestJSON: []byte(`{"scope":"selected"}`)}))
	require.Equal(t, "User import (file 42)", userJobAuditName(repo.AsyncJob{JobType: domainiam.UserImportJobType, RequestJSON: []byte(`{"sourceFileId":42}`)}))
	require.Equal(t, "User import", userJobAuditName(repo.AsyncJob{JobType: domainiam.UserImportJobType, RequestJSON: []byte(`{}`)}))
}
