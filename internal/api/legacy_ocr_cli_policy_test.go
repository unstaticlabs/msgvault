package api

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/authz"
)

func TestCLIRunAllowsOnlyTheArchivedOCRMaintenanceCommands(t *testing.T) {
	require.Equal(t, authz.RoleAdmin, operationMinimumRole["runCLI"])
	for _, args := range [][]string{
		{"documents", "retire", "test-profile", "--yes"},
		{"documents", "purge-derived", "--hash", "synthetic", "--yes"},
	} {
		require.True(t, cliRunCommandAllowed(args))
		require.False(t, delegatedCLIRunAdmitted(args, &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionDraftEdit, agentgrant.PermissionDraftDelete}}))
	}
	for _, args := range [][]string{{"documents"}, {"documents", "build"}, {"documents", "vectors", "retire"}, {"documents", "consent-mistral"}} {
		require.False(t, cliRunCommandAllowed(args))
	}
}
