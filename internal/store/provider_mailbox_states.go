package store

import (
	"context"
	"fmt"
	"strings"
)

// ProviderMailboxStateUnknown represents unavailable provider metadata.
const ProviderMailboxStateUnknown = "unknown"

type providerMailboxState struct {
	inbox string
	read  string
}

// providerMailboxStates hydrates a bounded set of messages with the provider
// Inbox and read state that MailboxStateSelectSQL derives, so message detail
// and list rows agree with the Explore projection. A message the projection
// does not mention has no provider observation and is unknown.
func (s *Store) providerMailboxStates(ctx context.Context, ids []int64) (map[int64]providerMailboxState, error) {
	states := make(map[int64]providerMailboxState, len(ids))
	if len(ids) == 0 {
		return states, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, s.Rebind("SELECT message_id, inbox_state, read_state FROM ("+MailboxStateSelectSQL("")+") state WHERE message_id IN ("+strings.Join(placeholders, ",")+")"), args...)
	if err != nil {
		return nil, fmt.Errorf("read provider mailbox states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var state providerMailboxState
		if err := rows.Scan(&id, &state.inbox, &state.read); err != nil {
			return nil, err
		}
		states[id] = state
	}
	return states, rows.Err()
}
