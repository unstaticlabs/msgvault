package query

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// noVisibleParticipant is an ID no participant can have. It stands for a
// participant that the caller may not see, so that a read limited to it runs
// normally and answers as for one that does not exist.
const noVisibleParticipant int64 = math.MaxInt64

// participantEvidenceSQL lists the participants that messages mention, with
// whether a visible source (seen) and any other source (elsewhere) does. A
// predicate on participant_id narrows it when only some matter.
func participantEvidenceSQL(ctx context.Context, participants string) string {
	ids := sourcescope.IDs(ctx)
	visible := make([]string, 0, len(ids)+1)
	visible = append(visible, strconv.FormatInt(noVisibleSource, 10)) // No sources is no valid list.
	for _, id := range ids {
		visible = append(visible, strconv.FormatInt(id, 10))
	}
	where := ""
	if participants != "" {
		where = " WHERE participant_id IN (" + participants + ")"
	}
	return `SELECT participant_id, bool_or(visible) AS seen, bool_or(NOT visible) AS elsewhere FROM (
		SELECT DISTINCT participant_id, visible FROM (
			SELECT sender_id AS participant_id, source_id IN (` + strings.Join(visible, ",") + `) AS visible
			FROM messages WHERE sender_id IS NOT NULL
			UNION ALL
			SELECT mr.participant_id, m.source_id IN (` + strings.Join(visible, ",") + `)
			FROM message_recipients mr JOIN messages m ON m.id = mr.message_id
			UNION ALL
			SELECT cp.participant_id, m.visible
			FROM conversation_participants cp JOIN (
				SELECT DISTINCT conversation_id, source_id IN (` + strings.Join(visible, ",") + `) AS visible FROM messages
			) m ON m.conversation_id = cp.conversation_id
		)` + where + `
	) GROUP BY participant_id`
}

// peopleDirectorySQL renders the relation that names identities: one row per
// canonical ID with its label, members and search values. An unrestricted
// request reads the committed dataset. For a request limited to some sources,
// a row holds what the visible members say: an identity that another source
// mentions too, or whose curated name shownNamesContext does not list, loses
// its other members and its curated name. An identity without a visible member
// has no row. The additional person_id is the smallest visible member, which
// names the identity to the caller. scores is the relation of
// visibleScoresSQL; without it a limited request reads every score as 0.
func (e *DuckDBEngine) peopleDirectorySQL(ctx context.Context, scores string) string {
	committed := "read_parquet('" + quoteIdentitySQLPath(e.parquetPath(identityindex.DatasetPeople)) + "')"
	if !sourcescope.Restricted(ctx) {
		return committed
	}
	ids := sourcescope.IDs(ctx)
	visible := make([]string, len(ids))
	for i, id := range ids {
		visible[i] = strconv.FormatInt(id, 10)
	}
	rollups := "list_filter(d.source_rollups, lambda r: list_contains([" + strings.Join(visible, ",") + "]::BIGINT[], r.source_id))"
	shown := shownNamesSQL(ctx)
	if scores == "" {
		scores = "(SELECT NULL::BIGINT AS canonical_id, 0 AS current_temperature, 0 AS peak_temperature, 0 AS peak_year WHERE false)"
	}
	return `(
	WITH evidence AS (` + participantEvidenceSQL(ctx, "") + `
	), member AS (
		SELECT canonical_id, unnest(member_ids) AS participant_id FROM ` + committed + `
	), identity AS (
		SELECT m.canonical_id, min(m.participant_id) AS person_id,
		       list(m.participant_id ORDER BY m.participant_id) AS visible_ids,
		       bool_or(v.elsewhere) AS elsewhere
		FROM member m JOIN evidence v ON v.participant_id = m.participant_id AND v.seen
		GROUP BY m.canonical_id
	), scoped AS (
		SELECT d.*, i.person_id, i.visible_ids, ` + rollups + ` AS visible_rollups,
		       NOT i.elsewhere AND len(i.visible_ids) = len(d.member_ids)
		       AND len(list_filter(d.search_primitives, lambda p: p.source = 'person' AND NOT list_contains(` + shown + `, p.participant_id))) = 0 AS whole,
		       list_filter(d.search_primitives, lambda p: p.source <> 'person' AND list_contains(i.visible_ids, p.participant_id)) AS visible_primitives
		FROM ` + committed + ` d JOIN identity i USING (canonical_id)
	), named AS (
		SELECT *, list_filter(visible_primitives, lambda p: p.kind = 'name')[1].display_value AS visible_name,
		       coalesce(list_filter(visible_primitives, lambda p: p.participant_id = person_id AND p.kind = 'phone')[1].display_value,
		                list_filter(visible_primitives, lambda p: p.participant_id = person_id AND p.kind = 'email')[1].display_value,
		                list_filter(visible_primitives, lambda p: p.participant_id = person_id)[1].display_value,
		                'Unknown person #' || person_id) AS visible_fallback
		FROM scoped
	)
	SELECT named.* EXCLUDE (visible_ids, visible_rollups, whole, visible_primitives, visible_name, visible_fallback) REPLACE (
		CASE WHEN whole THEN display_label ELSE coalesce(visible_name, visible_fallback) END AS display_label,
		CASE WHEN whole THEN partial_label ELSE visible_name IS NULL END AS partial_label,
		visible_ids AS member_ids,
		CASE WHEN whole THEN search_values ELSE list_distinct(list_concat(
			list_transform(visible_primitives, lambda p: p.match_value),
			list_transform(visible_primitives, lambda p: lower(p.display_value)))) END AS search_values,
		CASE WHEN whole THEN search_primitives ELSE visible_primitives END AS search_primitives,
		coalesce(score.current_temperature, 0) AS current_temperature,
		coalesce(score.peak_temperature, 0) AS peak_temperature,
		coalesce(score.peak_year, 0) AS peak_year,
		list_max(list_transform(visible_rollups, lambda r: r.last_at)) AS last_at
	)
	FROM named LEFT JOIN ` + scores + ` score ON score.canonical_id = named.canonical_id
)`
}

// visibleIdentity is what a caller limited to some sources reads of a linked
// identity.
type visibleIdentity struct {
	// CanonicalID names the identity inside the cache. It can be a participant
	// that the caller does not see; PersonID is the smallest one it does see.
	CanonicalID, PersonID int64
	// Label is the curated name if the caller may read it, and else the name
	// that the visible participants give.
	Label string
	// Seen reports that the caller sees the requested participant itself.
	Seen bool
	// Whole reports that the caller sees every participant of the identity, and
	// that no other source mentions any of them, and may read the curated name.
	Whole bool
}

// visibleIdentities returns, for each given participant, the identity that it
// belongs to as the sources of the request show it. A participant whose
// identity no visible source mentions is absent.
func (e *DuckDBEngine) visibleIdentities(ctx context.Context, participantIDs []int64) (map[int64]visibleIdentity, error) {
	visible := make(map[int64]visibleIdentity, len(participantIDs))
	if len(participantIDs) == 0 {
		return visible, nil
	}
	if e.analyticsDir == "" {
		return nil, &CacheUnavailableError{Readiness: CacheAbsent}
	}
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	clusters := "read_parquet('" + quoteIdentitySQLPath(e.parquetPath(datasetParticipantClusters)) + "')"
	names, shown := quoteIdentitySQLPath(e.parquetPath(datasetPersonDisplayNames)), shownNamesSQL(ctx)
	rows, err := e.db.QueryContext(ctx, `WITH clusters AS (
		SELECT participant_id, canonical_id FROM `+clusters+`
	), requested AS (
		SELECT r.id, coalesce(c.canonical_id, r.id) AS canonical_id
		FROM (SELECT DISTINCT unnest(?::BIGINT[]) AS id) r LEFT JOIN clusters c ON c.participant_id = r.id
	), member AS (
		SELECT canonical_id, canonical_id AS participant_id FROM requested
		UNION
		SELECT canonical_id, participant_id FROM clusters WHERE canonical_id IN (SELECT canonical_id FROM requested)
	), evidence AS (`+participantEvidenceSQL(ctx, "SELECT participant_id FROM member")+`
	), identity AS (
		SELECT m.canonical_id, min(m.participant_id) FILTER (WHERE v.seen) AS person_id,
		       coalesce(bool_and(v.seen AND NOT v.elsewhere), FALSE) AND count(*) = count(v.participant_id)
		       AND NOT coalesce(bool_or(m.participant_id IN (SELECT participant_id FROM read_parquet('`+names+`'))
		           AND NOT list_contains(`+shown+`, m.participant_id)), FALSE) AS whole
		FROM member m LEFT JOIN evidence v USING (participant_id)
		GROUP BY m.canonical_id
	), labeled AS (
		SELECT i.*, COALESCE(`+sqlPersonNameOverrideExpr(e.parquetPath(datasetPersonDisplayNames),
		"list_contains("+shown+", pnv.participant_id) AND pnv.participant_id IN (SELECT participant_id FROM member WHERE canonical_id = i.canonical_id)")+
		`, `+sqlPersonDisplayLabelExpr(
		sqlClusterBestNameExpr("pbn.id IN (SELECT m.participant_id FROM member m JOIN evidence v USING (participant_id) WHERE v.seen AND m.canonical_id = i.canonical_id)"), "pb")+`) AS label
		FROM identity i JOIN participants pb ON pb.id = i.person_id
	)
	SELECT r.id, l.canonical_id, l.person_id, l.label, coalesce(v.seen, FALSE), l.whole
	FROM requested r JOIN labeled l USING (canonical_id) LEFT JOIN evidence v ON v.participant_id = r.id`, participantIDs)
	if err != nil {
		return nil, fmt.Errorf("read visible identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var identity visibleIdentity
		if err := rows.Scan(&id, &identity.CanonicalID, &identity.PersonID, &identity.Label, &identity.Seen, &identity.Whole); err != nil {
			return nil, fmt.Errorf("scan visible identity: %w", err)
		}
		visible[id] = identity
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate visible identities: %w", err)
	}
	return visible, nil
}

// PeopleVisibility reports which people a request limited to some sources may
// read in full. The archive store decides it: the cache does not hold all the
// evidence that ties a person to a source.
type PeopleVisibility func(ctx context.Context, personIDs []int64) (map[int64]bool, error)

type shownNamesKey struct{}

// shownNamesSQL lists the participants whose curated person name the request
// may read. It is empty unless shownNamesContext recorded the answer.
func shownNamesSQL(ctx context.Context) string {
	shown, _ := ctx.Value(shownNamesKey{}).([]int64)
	return bigintListSQL(shown)
}

func bigintListSQL(ids []int64) string {
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = strconv.FormatInt(id, 10)
	}
	return "[" + strings.Join(values, ",") + "]::BIGINT[]"
}

// shownNamesContext records the curated names that a limited request may read.
// The cache proposes the people whose participants no other source mentions, and
// visible decides. Without a decision no curated name is shown or searched.
func (e *DuckDBEngine) shownNamesContext(ctx context.Context, visible PeopleVisibility) (context.Context, error) {
	if visible == nil || e.analyticsDir == "" {
		return ctx, nil
	}
	participants, err := e.curatedParticipants(ctx)
	if err != nil || len(participants) == 0 {
		return ctx, err
	}
	people := slices.Sorted(maps.Keys(participants))
	allowed, err := visible(ctx, people)
	if err != nil {
		return nil, fmt.Errorf("check visible people: %w", err)
	}
	shown := []int64{}
	for _, person := range people {
		if allowed[person] {
			shown = append(shown, participants[person]...)
		}
	}
	return context.WithValue(ctx, shownNamesKey{}, shown), nil
}

// curatedParticipants returns the participants of each person that has a curated
// name and whose participants only the visible sources mention.
func (e *DuckDBEngine) curatedParticipants(ctx context.Context) (map[int64][]int64, error) {
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	names := "read_parquet('" + quoteIdentitySQLPath(e.parquetPath(datasetPersonDisplayNames)) + "')"
	rows, err := e.db.QueryContext(ctx, `WITH evidence AS (`+participantEvidenceSQL(ctx, "SELECT participant_id FROM "+names)+`)
	SELECT n.person_id, n.participant_id FROM `+names+` n LEFT JOIN evidence v USING (participant_id)
	QUALIFY coalesce(bool_and(v.seen AND NOT v.elsewhere) OVER (PARTITION BY n.person_id), FALSE)
	    AND count(*) OVER (PARTITION BY n.person_id) = count(v.participant_id) OVER (PARTITION BY n.person_id)`)
	if err != nil {
		return nil, fmt.Errorf("read curated people: %w", err)
	}
	defer func() { _ = rows.Close() }()
	participants := map[int64][]int64{}
	for rows.Next() {
		var person, participant int64
		if err := rows.Scan(&person, &participant); err != nil {
			return nil, fmt.Errorf("scan curated person: %w", err)
		}
		participants[person] = append(participants[person], participant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate curated people: %w", err)
	}
	return participants, nil
}

// visibleIdentityCTE names every identity that a visible source mentions by its
// smallest visible participant, so that groups sort and page by the ID that the
// caller reads.
func (e *DuckDBEngine) visibleIdentityCTE(ctx context.Context) string {
	return `visible_identities AS MATERIALIZED (
	SELECT coalesce(vc.canonical_id, ve.participant_id) AS canonical_id, min(ve.participant_id) AS visible_id
	FROM (` + participantEvidenceSQL(ctx, "") + `) ve
	LEFT JOIN read_parquet('` + quoteIdentitySQLPath(e.parquetPath(datasetParticipantClusters)) + `') vc ON vc.participant_id = ve.participant_id
	WHERE ve.seen GROUP BY 1
`
}

// byVisibleIdentity groups the participant dimension by the visible ID. The
// scoped engine adds the labels to the page.
func (spec groupExpressions) byVisibleIdentity() groupExpressions {
	spec.key, spec.groupBy = "CAST(visible_id AS VARCHAR)", "visible_id"
	spec.label, spec.pageLabel = "''", ""
	spec.fromSuffix = " JOIN visible_identities vi ON vi.canonical_id = " + spec.source + ".person_id"
	return spec
}
