package store

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/sourcescope"
)

// ScopedRecord names a kind of record a caller addresses by ID.
type ScopedRecord string

const (
	ScopedPerson             ScopedRecord = "person"
	ScopedEmployment         ScopedRecord = "employment"
	ScopedPersonRelationship ScopedRecord = "person_relationship"
	ScopedOrganization       ScopedRecord = "organization"
	ScopedMatchCandidate     ScopedRecord = "identity_match_candidate"
	ScopedDailyNoteEntry     ScopedRecord = "daily_note_entry"
	// ScopedParticipant is one observed address, ScopedIdentity the
	// participants linked to it and the person bound to them.
	ScopedParticipant ScopedRecord = "participant"
	ScopedIdentity    ScopedRecord = "identity"
)

// visibleRecordsChunk bounds the IDs of one visibility query.
const visibleRecordsChunk = 200

// sourceTest renders a clause on the column that holds a source ID.
type sourceTest func(column string) string

// sourceTests returns the clauses for the request's visible sources and for
// all the others. Both take the same arguments.
func sourceTests(ctx context.Context) (visible, hidden sourceTest, args []any) {
	_, args = sourceScopeClause(ctx, "")
	visible = func(column string) string {
		clause, _ := sourceScopeClause(ctx, column)
		return clause
	}
	hidden = func(column string) string {
		return " AND NOT (" + strings.TrimPrefix(visible(column), " AND ") + ")"
	}
	return visible, hidden, args
}

// participantSourceEvidence lists where a participant is tied to a source.
// The first %s is the participant column, the second the clause on the source.
//
// The message lookups read in index order and stop at the first match. Written
// as EXISTS with a join, PostgreSQL can choose to scan the whole archive again
// for every participant. No index starts with the participant of a reaction, so
// that branch is a set that the query computes once.
var participantSourceEvidence = []struct{ query, source string }{
	{`EXISTS (SELECT 1 FROM messages scope_m WHERE scope_m.sender_id = %s%s)`, "scope_m.source_id"},
	{`(SELECT 1 FROM message_recipients scope_r WHERE scope_r.participant_id = %s%s ORDER BY scope_r.recipient_type LIMIT 1) IS NOT NULL`,
		"(SELECT scope_m.source_id FROM messages scope_m WHERE scope_m.id = scope_r.message_id)"},
	{`%s IN (SELECT scope_r.participant_id FROM reactions scope_r JOIN messages scope_m ON scope_m.id = scope_r.message_id WHERE 1=1%s)`,
		"scope_m.source_id"},
	{`EXISTS (SELECT 1 FROM conversation_participants scope_r WHERE scope_r.participant_id = %s%s)`,
		"(SELECT scope_c.source_id FROM conversations scope_c WHERE scope_c.id = scope_r.conversation_id)"},
	{`EXISTS (SELECT 1 FROM participant_contact_observations scope_m WHERE scope_m.participant_id = %s AND scope_m.source_id IS NOT NULL%s)`,
		"scope_m.source_id"},
}

// participantEvidence matches a participant tied to a source that test admits.
func participantEvidence(participant string, test sourceTest, testArgs []any) (string, []any) {
	branches := make([]string, len(participantSourceEvidence))
	var args []any
	for i, evidence := range participantSourceEvidence {
		branches[i] = fmt.Sprintf(evidence.query, participant, test(evidence.source))
		args = append(args, testArgs...)
	}
	return strings.Join(branches, " OR "), args
}

// personScopeClause keeps the people whose archive evidence lies entirely in
// the request's visible sources. A profile, its facts and its activity merge
// everything known about a person without recording the source of each value,
// so a person who also appears in another source is left out as a whole, and so
// is one that no visible source mentions. An unrestricted request adds nothing.
func personScopeClause(ctx context.Context, person string) (string, []any) {
	if !sourcescope.Restricted(ctx) {
		return "", nil
	}
	visible, hidden, sourceArgs := sourceTests(ctx)
	evidence := func(test sourceTest) (string, []any) {
		tied, args := participantEvidence("scope_pp.participant_id", test, sourceArgs)
		return `EXISTS (SELECT 1 FROM person_participants scope_pp WHERE scope_pp.person_id = ` + person +
			` AND (` + tied + `))`, args
	}
	seen, args := evidence(visible)
	unseen, unseenArgs := evidence(hidden)
	args = append(args, unseenArgs...)
	// Facts outlive a changed identity binding, so the sweep journal counts too.
	journal := `EXISTS (SELECT 1 FROM person_sweep_changes scope_m WHERE scope_m.person_id = ` + person +
		` AND scope_m.source_id IS NOT NULL` + hidden("scope_m.source_id") + `)`
	args = append(args, sourceArgs...)
	return " AND " + seen + " AND NOT " + unseen + " AND NOT " + journal, args
}

// organizationScopeClause hides an organization that employs, or employed, a
// person the request may not see.
func organizationScopeClause(ctx context.Context, organization string) (string, []any) {
	person, args := personScopeClause(ctx, "scope_e.person_id")
	if person == "" {
		return "", nil
	}
	// A merge moves the employments, so a retired organization follows every
	// later merge to the one that holds them.
	return ` AND NOT EXISTS (
		WITH RECURSIVE scope_heir(id) AS (
			SELECT scope_o.id FROM organizations scope_o WHERE scope_o.id = ` + organization + `
			UNION
			SELECT scope_o.merged_into_id FROM organizations scope_o JOIN scope_heir ON scope_heir.id = scope_o.id
			WHERE scope_o.merged_into_id IS NOT NULL
		)
		SELECT 1 FROM employments scope_e JOIN scope_heir ON scope_heir.id = scope_e.organization_id
		WHERE NOT (1=1` + person + `))`, args
}

// matchCandidateScopeClause keeps the match candidates drawn only from visible
// sources. One that records no source, such as an address-book match, is
// hidden.
func matchCandidateScopeClause(ctx context.Context, candidate string) (string, []any) {
	if !sourcescope.Restricted(ctx) {
		return "", nil
	}
	visible, visibleArgs := sourceScopeClause(ctx, "scope_cs.source_id")
	visible = strings.TrimPrefix(visible, " AND ")
	var args []any
	clause := ` AND EXISTS (SELECT 1 FROM identity_match_candidate_sources scope_cs WHERE scope_cs.candidate_id = ` + candidate + `)`
	clause += ` AND NOT EXISTS (SELECT 1 FROM identity_match_candidate_sources scope_cs WHERE scope_cs.candidate_id = ` + candidate +
		` AND NOT (` + visible + `))`
	args = append(args, visibleArgs...)
	clause += ` AND NOT EXISTS (SELECT 1 FROM identity_match_evidence scope_ev
		JOIN identity_match_evidence_sources scope_cs ON scope_cs.evidence_id = scope_ev.id
		WHERE scope_ev.candidate_id = ` + candidate + ` AND NOT (` + visible + `))`
	args = append(args, visibleArgs...)
	left, leftArgs := matchEndpointScope(ctx, "scope_c.left_kind", "scope_c.left_id")
	right, rightArgs := matchEndpointScope(ctx, "scope_c.right_kind", "scope_c.right_id")
	clause += ` AND EXISTS (SELECT 1 FROM identity_match_candidates scope_c WHERE scope_c.id = ` + candidate +
		` AND (` + left + `) AND (` + right + `))`
	args = append(args, leftArgs...)
	return clause, append(args, rightArgs...)
}

// matchEndpointScope matches one side of a match candidate that a restricted
// request may see. An address-book resource names no source and never matches.
func matchEndpointScope(ctx context.Context, kind, id string) (string, []any) {
	identity, args := identityScopeClause(ctx, id)
	observation, observationArgs := sourceScopeClause(ctx, "scope_m.source_id")
	person, personArgs := personScopeClause(ctx, id)
	owner, ownerArgs := personScopeClause(ctx, "scope_cp.person_id")
	clause := `(` + kind + ` = 'participant'` + identity + `)
		OR (` + kind + ` = 'observation' AND EXISTS (SELECT 1 FROM participant_contact_observations scope_m WHERE scope_m.id = ` + id + observation + `))
		OR (` + kind + ` = 'person'` + person + `)
		OR (` + kind + ` = 'contact_point' AND EXISTS (SELECT 1 FROM person_contact_points scope_cp WHERE scope_cp.id = ` + id + owner + `))`
	args = append(args, observationArgs...)
	args = append(args, personArgs...)
	return clause, append(args, ownerArgs...)
}

// identityScopeClause keeps the participants whose whole identity the request
// may see: a visible source mentions the participant, no other source mentions
// any participant linked to it, and no person bound to them is hidden. Work
// that shows or changes the identity as a unit needs this rule.
func identityScopeClause(ctx context.Context, participant string) (string, []any) {
	if !sourcescope.Restricted(ctx) {
		return "", nil
	}
	clause, args := participantScopeClause(ctx, participant)
	_, hidden, sourceArgs := sourceTests(ctx)
	elsewhere, elsewhereArgs := participantEvidence("scope_l.id", hidden, sourceArgs)
	person, personArgs := personScopeClause(ctx, "scope_lp.person_id")
	clause += ` AND NOT EXISTS (
		WITH RECURSIVE scope_l(id) AS (
			SELECT scope_p.id FROM participants scope_p WHERE scope_p.id = ` + participant + `
			UNION
			SELECT CASE WHEN scope_e.participant_a = scope_l.id THEN scope_e.participant_b ELSE scope_e.participant_a END
			FROM participant_links scope_e JOIN scope_l ON scope_e.participant_a = scope_l.id OR scope_e.participant_b = scope_l.id
		)
		SELECT 1 FROM scope_l WHERE (` + elsewhere + `)
		OR EXISTS (SELECT 1 FROM person_participants scope_lp WHERE scope_lp.participant_id = scope_l.id AND NOT (1=1` + person + `)))`
	args = append(args, elsewhereArgs...)
	return clause, append(args, personArgs...)
}

// requireVisibleIdentitiesTx refuses, as for a missing participant, work on an
// identity the request may not see as a whole.
func requireVisibleIdentitiesTx(ctx context.Context, tx *loggedTx, participants ...int64) error {
	if !sourcescope.Restricted(ctx) {
		return nil
	}
	visible, err := visibleRecords(ctx, tx, ScopedIdentity, participants)
	if err != nil {
		return err
	}
	for _, id := range participants {
		if !visible[id] {
			return fmt.Errorf("participant %d: %w", id, ErrParticipantNotFound)
		}
	}
	return nil
}

// dailyNoteScopeClause hides a note linked to a person the request may not see.
func dailyNoteScopeClause(ctx context.Context, entry string) (string, []any) {
	person, args := personScopeClause(ctx, "scope_np.person_id")
	if person == "" {
		return "", nil
	}
	return ` AND NOT EXISTS (SELECT 1 FROM daily_note_entry_persons scope_np WHERE scope_np.entry_id = ` + entry +
		` AND NOT (1=1` + person + `))`, args
}

// participantScopeClause keeps the participants a visible source mentions.
func participantScopeClause(ctx context.Context, participant string) (string, []any) {
	if !sourcescope.Restricted(ctx) {
		return "", nil
	}
	visible, _, sourceArgs := sourceTests(ctx)
	evidence, args := participantEvidence(participant, visible, sourceArgs)
	return " AND (" + evidence + ")", args
}

// scopedRecords maps each record to its table and the scope clause of its ID.
var scopedRecords = map[ScopedRecord]struct {
	query string
	scope func(ctx context.Context) (string, []any)
}{
	ScopedPerson: {`SELECT r.id FROM persons r`, func(ctx context.Context) (string, []any) {
		return personScopeClause(ctx, "r.id")
	}},
	ScopedEmployment: {`SELECT r.id FROM employments r`, func(ctx context.Context) (string, []any) {
		person, args := personScopeClause(ctx, "r.person_id")
		organization, organizationArgs := organizationScopeClause(ctx, "r.organization_id")
		return person + organization, append(args, organizationArgs...)
	}},
	ScopedPersonRelationship: {`SELECT r.id FROM person_relationships r`, func(ctx context.Context) (string, []any) {
		source, args := personScopeClause(ctx, "r.source_person_id")
		target, targetArgs := personScopeClause(ctx, "r.target_person_id")
		return source + target, append(args, targetArgs...)
	}},
	ScopedOrganization: {`SELECT r.id FROM organizations r`, func(ctx context.Context) (string, []any) {
		return organizationScopeClause(ctx, "r.id")
	}},
	ScopedMatchCandidate: {`SELECT r.id FROM identity_match_candidates r`, func(ctx context.Context) (string, []any) {
		return matchCandidateScopeClause(ctx, "r.id")
	}},
	ScopedDailyNoteEntry: {`SELECT r.id FROM daily_note_entries r`, func(ctx context.Context) (string, []any) {
		return dailyNoteScopeClause(ctx, "r.id")
	}},
	ScopedParticipant: {`SELECT r.id FROM participants r`, func(ctx context.Context) (string, []any) {
		return participantScopeClause(ctx, "r.id")
	}},
	ScopedIdentity: {`SELECT r.id FROM participants r`, func(ctx context.Context) (string, []any) {
		return identityScopeClause(ctx, "r.id")
	}},
}

// VisibleRecordsContext returns which of the given records the request's
// source scope admits. A record that does not exist is not visible.
func (s *Store) VisibleRecordsContext(ctx context.Context, record ScopedRecord, ids []int64) (map[int64]bool, error) {
	return visibleRecords(ctx, s.db, record, ids)
}

func visibleRecords(ctx context.Context, q contextRowsQuerier, record ScopedRecord, ids []int64) (map[int64]bool, error) {
	definition, ok := scopedRecords[record]
	if !ok {
		return nil, fmt.Errorf("check record visibility: unknown record %q", record)
	}
	visible := make(map[int64]bool, len(ids))
	scope, scopeArgs := definition.scope(ctx)
	for chunk := range slices.Chunk(ids, visibleRecordsChunk) {
		in, args := messageExportInClause("r.id", chunk)
		if err := collectVisibleRecords(ctx, q, visible, definition.query+` WHERE `+in+scope, append(args, scopeArgs...)); err != nil {
			return nil, fmt.Errorf("check %s visibility: %w", record, err)
		}
	}
	return visible, nil
}

func collectVisibleRecords(ctx context.Context, q contextRowsQuerier, visible map[int64]bool, query string, args []any) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		visible[id] = true
	}
	return rows.Err()
}
