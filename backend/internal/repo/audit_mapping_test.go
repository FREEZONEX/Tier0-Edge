package repo_test

import (
	"testing"

	"backend/internal/repo"
	"github.com/stretchr/testify/require"
)

func TestAuditBusinessTypeMappingNewActions(t *testing.T) {
	cases := []struct {
		name string
		code int64
	}{
		{"Publish", repo.AuditBizPublish},
		{"Revoke", repo.AuditBizRevoke},
		{"Probe", repo.AuditBizProbe},
		{"Validate", repo.AuditBizValidate},
		{"Credential", repo.AuditBizCredential},
		{"Transact", repo.AuditBizTransact},
		{"Invoke", repo.AuditBizInvoke},
		{"Cancel", repo.AuditBizCancel},
		{"Retry", repo.AuditBizRetry},
		{"Approve", repo.AuditBizApprove},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.code, repo.AuditBusinessTypeCode(c.name))
			require.Equal(t, c.name, repo.AuditBusinessTypeName(c.code))
		})
	}
}

func TestAuditBusinessTypeMappingAllActions(t *testing.T) {
	actions := []string{
		"Create", "Update", "Delete", "Enable", "Disable", "Import", "Export",
		"Start", "Stop", "Login", "Logout", "ResetPassword", "AssignRole",
		"Replace", "Activate", "Install", "Uninstall", "Save", "Copy", "Deploy",
		"Mark", "Unmark", "BindUNS", "Confirm", "Restore", "Rollback",
		"MoveToRecycleBin", "View", "Publish", "Revoke", "Probe", "Validate",
		"Credential", "Transact", "Invoke", "Cancel", "Retry", "Approve",
	}
	for _, name := range actions {
		t.Run(name, func(t *testing.T) {
			code := repo.AuditBusinessTypeCode(name)
			require.NotZero(t, code, name)
			require.Equal(t, name, repo.AuditBusinessTypeName(code))
		})
	}
}
