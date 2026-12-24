package query

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// fetchProviderStateForMessageList hydrates a bounded result page, never the
// entire archive. It reads the same authority as message detail and labels.
func fetchProviderStateForMessageList(ctx context.Context, db store.SQLReader, rebind rebindFunc, prefix string, messages []MessageSummary) error {
	if len(messages) == 0 {
		return nil
	}
	ids := make([]any, len(messages))
	placeholders := make([]string, len(messages))
	positions := make(map[int64]int, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
		placeholders[i] = "?"
		positions[m.ID] = i
		messages[i].InboxState = "unknown"
		messages[i].ReadState = "unknown"
	}
	rows, err := db.QueryContext(ctx, rebind("SELECT message_id, inbox_state, read_state FROM ("+store.MailboxStateSelectSQL(prefix)+") state WHERE message_id IN ("+strings.Join(placeholders, ",")+")"), ids...)
	if err != nil {
		return fmt.Errorf("read provider mailbox state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var inboxState, readState string
		if err := rows.Scan(&id, &inboxState, &readState); err != nil {
			return err
		}
		if i, ok := positions[id]; ok {
			messages[i].InboxState = inboxState
			messages[i].ReadState = readState
		}
	}
	return rows.Err()
}

func (e *DuckDBEngine) fetchProviderState(ctx context.Context, messages []MessageSummary) error {
	if len(messages) == 0 {
		return nil
	}
	if e.sqliteEngine != nil {
		return e.sqliteEngine.fetchProviderState(ctx, messages)
	}
	// The scanner bundles an older SQLite library that cannot inspect newer
	// FTS declarations. Read this bounded page through the native read-only
	// driver even when the caller supplied only an archive path.
	dsn := (&url.URL{Scheme: "file", Path: e.sqlitePath, RawQuery: "mode=ro"}).String()
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return fetchProviderStateForMessageList(ctx, db, noopRebind, "", messages)
}

func (e *SQLiteEngine) fetchProviderState(ctx context.Context, messages []MessageSummary) error {
	return fetchProviderStateForMessageList(ctx, store.ReadDBContext(ctx, e.db), e.dialect.Rebind, "", messages)
}
