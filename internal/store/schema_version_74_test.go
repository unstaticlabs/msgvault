package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Schema 74 adds four indexes and changes no table. An upgrade that stops
// between two indexes must keep the old version number, and the next run must
// finish it.
func TestSchemaVersion74UpgradeResumesAfterInterruption(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	ctx := t.Context()
	id := f.NewMessage().WithSubject("Synthetic preserved history").Create(t, f.Store)
	uid, err := f.Store.ArchiveUIDContext(ctx)
	require.NoError(err)

	indexes := []string{
		"idx_visual_publications_current_token",
		"idx_visual_publications_pending_token",
		"idx_imap_message_memberships_message",
		"idx_reactions_participant",
	}
	countSQL := "SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?"
	if f.Store.IsPostgreSQL() {
		countSQL = "SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = ?"
	}
	present := func() int {
		total := 0
		for _, name := range indexes {
			var count int
			require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(countSQL), name).Scan(&count))
			total += count
		}
		return total
	}
	require.Equal(len(indexes), present(), "a new archive has the indexes")
	// Three indexes are missing: the earlier run stopped after the first one.
	for _, name := range indexes[1:] {
		_, err = f.Store.DB().ExecContext(ctx, "DROP INDEX "+name)
		require.NoError(err)
	}
	_, err = f.Store.DB().ExecContext(ctx, "UPDATE archive_metadata SET value = '73' WHERE key = 'schema_version'")
	require.NoError(err)

	stopped, stop := context.WithCancel(ctx)
	stop()
	require.Error(f.Store.InitSchemaContext(stopped))
	version, err := f.Store.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(73, version, "a stopped upgrade does not claim the new version")

	for range 2 {
		require.NoError(f.Store.InitSchemaContext(ctx))
		require.NoError(f.Store.ValidateSchemaContext(ctx))
		assert.Equal(len(indexes), present())
		version, err = f.Store.SchemaVersionContext(ctx)
		require.NoError(err)
		assert.Equal(store.SchemaVersion, version)
		current, err := f.Store.ArchiveUIDContext(ctx)
		require.NoError(err)
		assert.Equal(uid, current)
		var subject string
		require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind("SELECT subject FROM messages WHERE id = ?"), id).Scan(&subject))
		assert.Equal("Synthetic preserved history", subject)
	}
}
