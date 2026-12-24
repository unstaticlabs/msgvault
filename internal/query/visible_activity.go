package query

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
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
	// meetings holds the transcripts whose group differs from the cached one.
	meetings [][]int64
	// effectiveAt is the time that every relationship score decays to.
	effectiveAt time.Time

	scoresMu sync.Mutex
	scores   *visibleScores
}

// visibleScores holds the relationship scores of the people of one
// visibleActivity.
type visibleScores struct {
	byPerson map[int64]visibleScore
	relation string
}

type visibleScore struct {
	Current, Peak, PeakYear int
}

// visibleActivityMemoEntries bounds the sets of sources that the engine
// remembers. Users with the same sources share an entry.
const visibleActivityMemoEntries = 16

type visibleActivityMemo struct {
	revision, key string
	activity      *visibleActivity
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

// integerRowsSQL is the relation of one list column, row, for integer rows. One
// string keeps the query small for the parser when there are many rows.
func integerRowsSQL(rows [][]int64) (string, error) {
	if len(rows) == 0 {
		return "(SELECT []::BIGINT[] AS row WHERE false)", nil
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return "", fmt.Errorf("encode integer rows: %w", err)
	}
	return `(SELECT unnest(from_json('` + string(encoded) + `', '["BIGINT[]"]')) AS row)`, nil
}

// visibleActivityFor returns the visible activity of a limited request. It
// depends on the committed cache and on the set of sources only, so the engine
// keeps it until the cache revision changes. The caller holds the cache read
// lock.
func (e *DuckDBEngine) visibleActivityFor(ctx context.Context) (*visibleActivity, error) {
	state, err := ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	sources := slices.Clone(sourcescope.IDs(ctx))
	slices.Sort(sources)
	grouper, _ := ctx.Value(meetingGrouperKey{}).(MeetingGrouper)
	revision, key := state.Revision(), fmt.Sprint(slices.Compact(sources), grouper != nil)
	find := func() *visibleActivity {
		for i, entry := range e.visibleMemo {
			if entry.revision == revision && entry.key == key {
				e.visibleMemo = slices.Insert(slices.Delete(e.visibleMemo, i, i+1), 0, entry)
				return entry.activity
			}
		}
		return nil
	}
	e.visibleMu.Lock()
	activity := find()
	e.visibleMu.Unlock()
	if activity != nil {
		return activity, nil
	}
	if activity, err = e.readVisibleActivity(ctx); err != nil {
		return nil, err
	}
	e.visibleMu.Lock()
	defer e.visibleMu.Unlock()
	if known := find(); known != nil {
		return known, nil // Another request read the same values.
	}
	e.visibleMemo = slices.DeleteFunc(e.visibleMemo, func(entry visibleActivityMemo) bool { return entry.revision != revision })
	e.visibleMemo = slices.Insert(e.visibleMemo, 0, visibleActivityMemo{revision, key, activity})
	e.visibleMemo = e.visibleMemo[:min(len(e.visibleMemo), visibleActivityMemoEntries)]
	return activity, nil
}

func (e *DuckDBEngine) readVisibleActivity(ctx context.Context) (*visibleActivity, error) {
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

// visibleMeetingGroups returns the visible transcripts whose group differs from
// the cached one, with the visible group. The choices of another source can
// join transcripts and can also keep them apart, so the grouper decides on every
// visible transcript.
func (e *DuckDBEngine) visibleMeetingGroups(ctx context.Context) ([][]int64, error) {
	rows, err := e.db.QueryContext(ctx, `SELECT g.message_id, g.group_id
		FROM `+e.datasetSQL(identityindex.DatasetMeetingGroups)+` g JOIN messages m ON m.id = g.message_id
		WHERE m.source_id IN `+visibleSourcesSQL(ctx)+`
		ORDER BY g.message_id`)
	if err != nil {
		return nil, fmt.Errorf("read visible meeting groups: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var messages []int64
	cached := map[int64]int64{}
	for rows.Next() {
		var message, group int64
		if err := rows.Scan(&message, &group); err != nil {
			return nil, fmt.Errorf("scan visible meeting group: %w", err)
		}
		messages = append(messages, message)
		cached[message] = group
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate visible meeting groups: %w", err)
	}
	if len(messages) == 0 {
		return nil, nil
	}
	visible := map[int64]int64{}
	if group, ok := ctx.Value(meetingGrouperKey{}).(MeetingGrouper); ok && group != nil {
		visible, err = group(ctx, messages)
		if err != nil {
			return nil, fmt.Errorf("group visible meetings: %w", err)
		}
	}
	return changedMeetingGroups(messages, cached, visible), nil
}

// changedMeetingGroups lists the messages whose visible group holds other
// messages than their cached group. A group with the same messages keeps the
// cached ID, which can name a message of another source. Each group ID is the
// smallest message of its group, so kept and changed IDs do not collide.
func changedMeetingGroups(messages []int64, cached, visible map[int64]int64) [][]int64 {
	group := func(message int64) int64 {
		if id, ok := visible[message]; ok {
			return id
		}
		return message
	}
	visibleOf, cachedOf := map[int64]map[int64]bool{}, map[int64]map[int64]bool{}
	add := func(sets map[int64]map[int64]bool, key, value int64) {
		if sets[key] == nil {
			sets[key] = map[int64]bool{}
		}
		sets[key][value] = true
	}
	for _, message := range messages {
		add(visibleOf, cached[message], group(message))
		add(cachedOf, group(message), cached[message])
	}
	var changed [][]int64
	for _, message := range messages {
		if len(visibleOf[cached[message]]) > 1 || len(cachedOf[group(message)]) > 1 {
			changed = append(changed, []int64{message, group(message)})
		}
	}
	return changed
}

// meetingsSQL is the relation of message_id and group_id. It names every
// transcript that the cache names: DuckDB plans the scores badly, and can run
// out of memory, when most transcripts have no row.
func (a *visibleActivity) meetingsSQL(cached string) (string, error) {
	if len(a.meetings) == 0 {
		return cached, nil
	}
	changed, err := integerRowsSQL(a.meetings)
	if err != nil {
		return "", err
	}
	return "(SELECT g.message_id, coalesce(v.row[2], g.group_id) AS group_id FROM " + cached +
		" g LEFT JOIN " + changed + " v ON v.row[1] = g.message_id)", nil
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
	return e.replaceActivitySQL(ctx, activity, query)
}

func (e *DuckDBEngine) readsSharedActivity(query string) bool {
	return slices.ContainsFunc([]string{
		"relationship_activity_expanded", "relationship_owner_",
		e.datasetSQL(datasetOwnerParticipants), e.datasetSQL(identityindex.DatasetMeetingGroups),
	}, func(relation string) bool { return strings.Contains(query, relation) })
}

func (e *DuckDBEngine) replaceActivitySQL(ctx context.Context, activity *visibleActivity, query string) (string, error) {
	sparse := e.visibleSparseActivitySQL(ctx, activity)
	groups := e.datasetSQL(identityindex.DatasetMeetingGroups)
	meetings, err := activity.meetingsSQL(groups)
	if err != nil {
		return "", err
	}
	return strings.NewReplacer(
		"relationship_activity_expanded", e.visibleActivitySQL(ctx, activity),
		"relationship_owner_canonicals", "(SELECT unnest("+bigintListSQL(slices.Concat(activity.owners, activity.senders))+") AS canonical_id)",
		"relationship_owner_event_messages", "(SELECT message_id FROM "+sparse+
			" WHERE entry_kind IN ('event', 'meeting') AND is_owner AND NOT email_invite)",
		e.datasetSQL(datasetOwnerParticipants), e.visibleOwnerParticipantsSQL(ctx),
		groups, meetings,
	).Replace(query), nil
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

// visibleScoresFor ranks the people of the visible activity against each other.
// The relation holds canonical_id, current_temperature, peak_temperature and
// peak_year. The scores live as long as the activity that they come from.
func (e *DuckDBEngine) visibleScoresFor(ctx context.Context, activity *visibleActivity) (*visibleScores, error) {
	activity.scoresMu.Lock()
	scores := activity.scores
	activity.scoresMu.Unlock()
	if scores != nil {
		return scores, nil
	}
	query, err := e.replaceActivitySQL(ctx, activity, identityindex.RelationshipTemperaturesSQL(
		"relationship_activity_expanded", e.datasetSQL(identityindex.DatasetMeetingGroups), activity.effectiveAt))
	if err != nil {
		return nil, err
	}
	rows, err := e.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("read visible relationship scores: %w", err)
	}
	defer func() { _ = rows.Close() }()
	scores = &visibleScores{byPerson: map[int64]visibleScore{}}
	var people [][]int64
	for rows.Next() {
		var person int64
		var score visibleScore
		if err := rows.Scan(&person, &score.Current, &score.Peak, &score.PeakYear); err != nil {
			return nil, fmt.Errorf("scan visible relationship score: %w", err)
		}
		scores.byPerson[person] = score
		people = append(people, []int64{person, int64(score.Current), int64(score.Peak), int64(score.PeakYear)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate visible relationship scores: %w", err)
	}
	relation, err := integerRowsSQL(people)
	if err != nil {
		return nil, err
	}
	scores.relation = "(SELECT row[1] AS canonical_id, row[2]::INTEGER AS current_temperature, row[3]::INTEGER AS peak_temperature, row[4]::INTEGER AS peak_year FROM " + relation + ")"
	activity.scoresMu.Lock()
	defer activity.scoresMu.Unlock()
	activity.scores = scores
	return scores, nil
}
