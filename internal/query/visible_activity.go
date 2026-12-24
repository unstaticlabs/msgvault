package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// MeetingGrouper joins the transcripts that record one meeting, by what the
// sources of the request show. It maps each given message to its group. The
// archive store decides it: the cache holds the groups of all sources, without
// the reason that joins two transcripts.
type MeetingGrouper func(ctx context.Context, messageIDs []int64) (map[int64]int64, error)

type meetingGrouperKey struct{}

// visibleActivity is what a request limited to some sources reads in place of
// the cached values that all sources decide: who the owner is, and which
// transcripts record one meeting.
type visibleActivity struct {
	// owners names the identities of the confirmed addresses of the sources.
	owners []int64
	// senders names the other identities that sent the account's own messages.
	senders []int64
	// meetings replaces the cached groups, and is nil when these are the same.
	meetings map[int64]int64
	// effectiveAt is the time that every relationship score decays to.
	effectiveAt time.Time
}

func (e *DuckDBEngine) datasetSQL(dataset string) string {
	return "read_parquet('" + quoteIdentitySQLPath(e.parquetPath(dataset)) + "')"
}

func (e *DuckDBEngine) activityDatasetSQL() string {
	glob := filepath.Join(e.analyticsDir, identityindex.DatasetActivity, "**", "*.parquet")
	return "read_parquet('" + quoteIdentitySQLPath(glob) + "', hive_partitioning=true, union_by_name=true)"
}

func (e *DuckDBEngine) canonicalParticipantsSQL() string {
	return "(" + identityindex.CanonicalParticipantsSQL(e.datasetSQL(datasetParticipants), e.datasetSQL(datasetParticipantClusters)) + ")"
}

// visibleSourcesSQL lists the sources of a limited request.
func visibleSourcesSQL(ctx context.Context) string {
	ids := sourcescope.IDs(ctx)
	visible := make([]string, 0, len(ids)+1)
	visible = append(visible, strconv.FormatInt(noVisibleSource, 10)) // No sources is no valid list.
	for _, id := range ids {
		visible = append(visible, strconv.FormatInt(id, 10))
	}
	return "(" + strings.Join(visible, ",") + ")"
}

// ownMessagesSQL selects the sent messages of the visible sources with the
// identity that sent them for the account.
func (e *DuckDBEngine) ownMessagesSQL(ctx context.Context) string {
	return `SELECT m.id AS message_id, c.canonical_id
		FROM messages m JOIN ` + e.canonicalParticipantsSQL() + ` c ON c.participant_id = m.owner_participant_id
		WHERE m.is_from_me AND m.source_id IN ` + visibleSourcesSQL(ctx)
}

// visibleActivityFor reads the visible activity of a limited request. The
// caller holds the cache read lock.
func (e *DuckDBEngine) visibleActivityFor(ctx context.Context) (*visibleActivity, error) {
	hasActivity, err := hasNormalizedRelationshipActivity(e.analyticsDir)
	if err != nil || !hasActivity {
		return &visibleActivity{effectiveAt: time.Unix(0, 0).UTC()}, err
	}
	activity := &visibleActivity{}
	activity.owners, err = e.queryIDs(ctx, `SELECT c.canonical_id FROM `+e.canonicalParticipantsSQL()+` c
		WHERE EXISTS (SELECT 1 FROM `+e.visibleOwnerParticipantsSQL(ctx)+` o WHERE o.participant_id = c.participant_id)
		ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("read visible owners: %w", err)
	}
	activity.senders, err = e.queryIDs(ctx, `SELECT c.canonical_id FROM `+e.canonicalParticipantsSQL()+` c
		WHERE NOT list_contains(`+bigintListSQL(activity.owners)+`, c.canonical_id)
		  AND EXISTS (SELECT 1 FROM messages m WHERE m.is_from_me AND m.owner_participant_id = c.participant_id
		              AND m.source_id IN `+visibleSourcesSQL(ctx)+`)
		ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("read visible senders: %w", err)
	}
	activity.meetings, err = e.visibleMeetingGroups(ctx)
	if err != nil {
		return nil, err
	}
	var effectiveAt sql.NullTime
	if err := e.db.QueryRowContext(ctx, "SELECT max(temperature_effective_at) FROM "+
		e.datasetSQL(identityindex.DatasetPeople)).Scan(&effectiveAt); err != nil {
		return nil, fmt.Errorf("read relationship score time: %w", err)
	}
	activity.effectiveAt = time.Unix(0, 0).UTC()
	if effectiveAt.Valid {
		activity.effectiveAt = effectiveAt.Time.UTC()
	}
	return activity, nil
}

// queryIDs reads one ordered column of IDs and leaves out the repeated ones.
func (e *DuckDBEngine) queryIDs(ctx context.Context, query string) ([]int64, error) {
	rows, err := e.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return slices.Compact(ids), rows.Err()
}

// visibleMeetingGroups returns the groups of the visible transcripts when they
// differ from the cached ones, and else nil. Another source can only join
// transcripts, so a transcript that the cache leaves alone stays alone.
func (e *DuckDBEngine) visibleMeetingGroups(ctx context.Context) (map[int64]int64, error) {
	rows, err := e.db.QueryContext(ctx, `SELECT g.message_id, g.group_id
		FROM `+e.datasetSQL(identityindex.DatasetMeetingGroups)+` g JOIN messages m ON m.id = g.message_id
		WHERE m.source_id IN `+visibleSourcesSQL(ctx)+`
		QUALIFY count(*) OVER (PARTITION BY g.group_id) > 1
		ORDER BY g.message_id`)
	if err != nil {
		return nil, fmt.Errorf("read visible meeting groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	cached := map[int64]int64{}
	for rows.Next() {
		var message, group int64
		if err := rows.Scan(&message, &group); err != nil {
			return nil, fmt.Errorf("scan visible meeting group: %w", err)
		}
		cached[message] = group
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate visible meeting groups: %w", err)
	}
	if len(cached) == 0 {
		return nil, nil //nolint:nilnil // The cached groups join no visible transcripts.
	}
	messages := slices.Sorted(maps.Keys(cached))
	visible := map[int64]int64{}
	if group, ok := ctx.Value(meetingGrouperKey{}).(MeetingGrouper); ok && group != nil {
		visible, err = group(ctx, messages)
		if err != nil {
			return nil, fmt.Errorf("group visible meetings: %w", err)
		}
	}
	// A visible group is a part of one cached group. Equal numbers of groups
	// therefore mean equal groups.
	parts, whole := map[[2]int64]bool{}, map[int64]bool{}
	for _, message := range messages {
		group, ok := visible[message]
		if !ok {
			group = message
		}
		visible[message] = group
		parts[[2]int64{cached[message], group}] = true
		whole[cached[message]] = true
	}
	if len(parts) == len(whole) {
		return nil, nil //nolint:nilnil // The cached groups are correct.
	}
	return visible, nil
}

// meetingsSQL is the relation of message_id and group_id.
func (a *visibleActivity) meetingsSQL(cached string) string {
	if a.meetings == nil {
		return cached
	}
	rows := make([]string, 0, len(a.meetings))
	for _, message := range slices.Sorted(maps.Keys(a.meetings)) {
		rows = append(rows, fmt.Sprintf("(%d::BIGINT, %d::BIGINT)", message, a.meetings[message]))
	}
	return "(SELECT * FROM (VALUES " + strings.Join(rows, ",") + ") AS visible_meetings(message_id, group_id))"
}

// visibleSparseActivitySQL is the stored activity of the visible sources. An
// identity is the owner there only when these sources show it.
func (e *DuckDBEngine) visibleSparseActivitySQL(ctx context.Context, activity *visibleActivity) string {
	owner := "list_contains(" + bigintListSQL(activity.owners) + ", stored.canonical_id)"
	if len(activity.senders) > 0 {
		owner = "(" + owner + ` OR (stored.is_from_me AND stored.is_sender
			AND list_contains(` + bigintListSQL(activity.senders) + `, stored.canonical_id)
			AND (stored.message_id, stored.canonical_id) IN (` + e.ownMessagesSQL(ctx) + `)))`
	}
	return `(SELECT stored.* REPLACE (coalesce(stored.is_owner AND ` + owner + `, false) AS is_owner)
		FROM ` + e.activityDatasetSQL() + ` stored WHERE stored.source_id IN ` + visibleSourcesSQL(ctx) + `)`
}

// visibleActivitySQL is relationship_activity_expanded for the visible sources.
func (e *DuckDBEngine) visibleActivitySQL(ctx context.Context, activity *visibleActivity) string {
	return identityindex.ExpandedActivityRelation(
		e.visibleSparseActivitySQL(ctx, activity),
		e.datasetSQL(datasetConversationParticipants),
		e.datasetSQL(datasetParticipants),
		e.datasetSQL(datasetParticipantClusters),
		e.visibleOwnerParticipantsSQL(ctx),
	)
}

func (e *DuckDBEngine) visibleOwnerParticipantsSQL(ctx context.Context) string {
	return "(SELECT * FROM " + e.datasetSQL(datasetOwnerParticipants) + " WHERE source_id IN " + visibleSourcesSQL(ctx) + ")"
}

// limitActivitySQL makes a query read the visible activity: it replaces each
// relation that all sources decide with the same relation for the sources of
// the request. A query of an unrestricted request stays the same.
func (e *DuckDBEngine) limitActivitySQL(ctx context.Context, query string) (string, error) {
	if !sourcescope.Restricted(ctx) || !e.readsSharedActivity(query) {
		return query, nil
	}
	activity, err := e.visibleActivityFor(ctx)
	if err != nil {
		return "", err
	}
	return e.replaceActivitySQL(ctx, activity, query), nil
}

func (e *DuckDBEngine) readsSharedActivity(query string) bool {
	return slices.ContainsFunc([]string{
		"relationship_activity_expanded", "relationship_owner_",
		e.datasetSQL(datasetOwnerParticipants), e.datasetSQL(identityindex.DatasetMeetingGroups),
	}, func(relation string) bool { return strings.Contains(query, relation) })
}

func (e *DuckDBEngine) replaceActivitySQL(ctx context.Context, activity *visibleActivity, query string) string {
	sparse := e.visibleSparseActivitySQL(ctx, activity)
	groups := e.datasetSQL(identityindex.DatasetMeetingGroups)
	return strings.NewReplacer(
		"relationship_activity_expanded", e.visibleActivitySQL(ctx, activity),
		"relationship_owner_canonicals", "(SELECT unnest("+bigintListSQL(slices.Concat(activity.owners, activity.senders))+") AS canonical_id)",
		"relationship_owner_event_messages", "(SELECT message_id FROM "+sparse+
			" WHERE entry_kind IN ('event', 'meeting') AND is_owner AND NOT email_invite)",
		e.datasetSQL(datasetOwnerParticipants), e.visibleOwnerParticipantsSQL(ctx),
		groups, activity.meetingsSQL(groups),
	).Replace(query)
}

// queryVisible runs a query over the activity that the request may read. The
// caller holds the cache read lock.
func (e *DuckDBEngine) queryVisible(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	query, err := e.limitActivitySQL(ctx, query)
	if err != nil {
		return nil, err
	}
	return e.db.QueryContext(ctx, query, args...)
}

// visibleScoresSQL ranks the people of the visible activity against each
// other: canonical_id, current_temperature, peak_temperature and peak_year.
func (e *DuckDBEngine) visibleScoresSQL(ctx context.Context, activity *visibleActivity) string {
	return "(" + e.replaceActivitySQL(ctx, activity, identityindex.RelationshipTemperaturesSQL(
		"relationship_activity_expanded", e.datasetSQL(identityindex.DatasetMeetingGroups), activity.effectiveAt)) + ")"
}

// visibleScore returns the current score, the peak score and its year of one
// identity among the people of the visible activity.
func (e *DuckDBEngine) visibleScore(ctx context.Context, canonicalID int64) (current, peak, year int, err error) {
	activity, err := e.visibleActivityFor(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	err = e.db.QueryRowContext(ctx, "SELECT current_temperature, peak_temperature, peak_year FROM "+
		e.visibleScoresSQL(ctx, activity)+" WHERE canonical_id = ?", canonicalID).Scan(&current, &peak, &year)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, 0, nil
	}
	if err != nil {
		return 0, 0, 0, fmt.Errorf("read visible relationship score: %w", err)
	}
	return current, peak, year, nil
}
