package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestLegacyOCRSnapshotRejectsMissingCommittedRows(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	for _, statement := range []string{
		`UPDATE archive_metadata SET value='32' WHERE key='schema_version'`,
		`DELETE FROM applied_migrations WHERE name='drop_document_index_v1'`,
		`INSERT INTO archive_metadata(key,value) VALUES ('usl_legacy_ocr_snapshot_v1','1:1:1')`,
	} {
		_, err := st.DB().ExecContext(ctx, statement)
		require.NoError(t, err)
	}
	require.ErrorContains(t, st.InitSchemaContext(ctx), "legacy OCR snapshot does not match its recorded row counts")
	version, err := st.SchemaVersionContext(ctx)
	require.NoError(t, err)
	require.Equal(t, 32, version)
	applied, err := st.IsMigrationAppliedContext(ctx, "drop_document_index_v1", 1)
	require.NoError(t, err)
	require.False(t, applied)
}

func TestForkSchemaRejectsPreviouslyRetiredUpstreamLayout(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	_, err := st.DB().ExecContext(ctx, `UPDATE archive_metadata SET value='42' WHERE key='schema_version'`)
	require.NoError(t, err)
	require.ErrorContains(t, st.InitSchemaUnlessCurrentContext(ctx), "incompatible with this fork")
	require.Error(t, st.ValidateSchemaContext(ctx))
	version, err := st.SchemaVersionContext(ctx)
	require.NoError(t, err)
	require.Equal(t, 42, version)
}

func TestCurrentForkSchemaRequiresIdentityAndAuthorityShape(t *testing.T) {
	for _, tc := range []struct{ name, statement, reason string }{
		{"no identity", `DELETE FROM archive_metadata WHERE key='usl_archive_layout'`, "read fork archive layout"},
		{"foreign identity", `UPDATE archive_metadata SET value='other' WHERE key='usl_archive_layout'`, "incompatible fork archive layout"},
		{"missing source grants", `DROP TABLE user_sources`, "source grants and Inbox authority"},
		{"missing OCR snapshot", `DROP TABLE usl_legacy_ocr_chunks`, "archived OCR chunk layout"},
		{"missing OCR cleanup", `DROP TRIGGER trg_usl_prune_unowned_ocr`, "archived OCR cleanup trigger"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			require.NoError(t, st.ValidateSchemaContext(ctx))
			statement := tc.statement
			if st.IsPostgreSQL() && tc.name == "missing OCR cleanup" {
				statement += " ON usl_legacy_ocr_occurrences"
			}
			_, err := st.DB().ExecContext(ctx, statement)
			require.NoError(t, err)
			require.ErrorContains(t, st.ValidateSchemaContext(ctx), tc.reason)
			require.ErrorContains(t, st.InitSchemaContext(ctx), tc.reason)
			require.ErrorContains(t, st.InitSchemaUnlessCurrentContext(ctx), tc.reason)
			version, err := st.SchemaVersionContext(ctx)
			require.NoError(t, err)
			require.Equal(t, store.SchemaVersion, version)
		})
	}
}
