package api

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/store"
)

// linkedScopeFixture holds linked identities that a hidden source mentions in
// part, in a real store and in a real analytical cache built from it.
type linkedScopeFixture struct {
	peopleScopeFixture

	// first and second are visible, each linked to a hidden participant: first
	// has the smaller ID of its pair, second the larger one.
	first, hiddenOfFirst, second, hiddenOfSecond int64
	hiddenAlone                                  int64
	quiet, busy                                  int64
}

func (f linkedScopeFixture) hidden() []int64 {
	return []int64{f.hiddenOfFirst, f.hiddenOfSecond, f.hiddenAlone}
}

func newLinkedScopeFixture(t *testing.T) linkedScopeFixture {
	t.Helper()
	require := require.New(t)
	f := linkedScopeFixture{peopleScopeFixture: newPeopleScopeFixture(t)}
	ctx := t.Context()
	participant := func(name, phone string, messages ...int64) int64 {
		id, err := f.st.EnsureParticipant(strings.ToLower(name)+"@linked.example.test", name, "linked.example.test")
		require.NoError(err)
		for _, message := range messages {
			require.NoError(f.st.ReplaceMessageRecipients(message, "to", append(f.recipients(t, message), id), nil))
		}
		if phone != "" {
			_, err = f.st.DB().ExecContext(ctx, f.st.Rebind(`UPDATE participants SET phone_number = ? WHERE id = ?`), phone, id)
			require.NoError(err)
			_, err = f.st.DB().ExecContext(ctx, f.st.Rebind(`INSERT INTO participant_identifiers
				(participant_id, identifier_type, identifier_value, display_value, is_primary) VALUES (?, 'phone', ?, ?, TRUE)`), id, phone, phone)
			require.NoError(err)
		}
		return id
	}
	f.first = participant("PLAINONE", "+15550101", f.seen.message)
	f.hiddenOfFirst = participant("CONCEALEDONE", "+15550901", f.unseen.message)
	f.hiddenOfSecond = participant("CONCEALEDTWO", "+15550902", f.unseen.message)
	f.second = participant("PLAINTWO", "+15550102", f.seen.message)
	f.hiddenAlone = participant("CONCEALEDALONE", "+15550903", f.unseen.message)
	for _, pair := range [][2]int64{{f.first, f.hiddenOfFirst}, {f.second, f.hiddenOfSecond}} {
		_, err := f.st.LinkParticipants(pair[0], pair[1])
		require.NoError(err)
	}
	_, _, err := f.st.CreatePersonFromParticipantWithDisplayNameContext(ctx, f.second, new("CONCEALEDCURATED"))
	require.NoError(err)

	// Both match "rank". The hidden source holds most messages of busy.
	f.quiet = participant("RANKQUIET", "", f.seen.message)
	f.busy = participant("RANKBUSY", "", f.unseen.message)
	conversation, err := f.st.EnsureConversation(ctx, f.seen.id, "rank-thread", "Synthetic")
	require.NoError(err)
	message, err := f.st.UpsertMessageContext(ctx, &store.Message{
		SourceID: f.seen.id, ConversationID: conversation, SourceMessageID: "rank-old", MessageType: "email",
	})
	require.NoError(err)
	require.NoError(f.st.ReplaceMessageRecipients(message, "to", []int64{f.busy}, nil))
	now := time.Now().UTC()
	_, err = f.st.DB().ExecContext(ctx, f.st.Rebind(`UPDATE messages SET sent_at = ?, is_from_me = TRUE`), now.AddDate(0, 0, -2))
	require.NoError(err)
	_, err = f.st.DB().ExecContext(ctx, f.st.Rebind(`UPDATE messages SET sent_at = ? WHERE id = ?`), now.AddDate(0, 0, -30), message)
	require.NoError(err)

	engine, _ := writeRelationshipsCache(t, now, f.cacheRows(t))
	f.srv.SetAnalyticsEngine(engine, "test")
	return f
}

func (f linkedScopeFixture) recipients(t *testing.T, message int64) []int64 {
	t.Helper()
	rows, err := f.st.DB().QueryContext(t.Context(), f.st.Rebind(
		`SELECT participant_id FROM message_recipients WHERE message_id = ? AND recipient_type = 'to' ORDER BY id`), message)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var ids []int64
	for rows.Next() {
		var id int64
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	return ids
}

// cacheRows exports the store as the rows of a cache.
func (f linkedScopeFixture) cacheRows(t *testing.T) relationshipsCacheRows {
	t.Helper()
	// Each query returns one text column per value; format renders the row.
	export := func(format, query string, columns int) []string {
		rows, err := f.st.DB().QueryContext(t.Context(), query)
		require.NoError(t, err, query)
		defer func() { require.NoError(t, rows.Close()) }()
		var out []string
		for rows.Next() {
			values, targets := make([]string, columns), make([]any, columns)
			for i := range values {
				targets[i] = &values[i]
			}
			require.NoError(t, rows.Scan(targets...))
			arguments := make([]any, columns)
			for i, value := range values {
				arguments[i] = strings.ReplaceAll(value, "'", "''")
			}
			out = append(out, fmt.Sprintf(format, arguments...))
		}
		require.NoError(t, rows.Err())
		return out
	}
	text := func(column string) string { return "COALESCE(CAST(" + column + " AS TEXT), '')" }
	list := func(columns ...string) string {
		for i := range columns {
			columns[i] = text(columns[i])
		}
		return strings.Join(columns, ", ")
	}
	rows := relationshipsCacheRows{
		recipients: export(`(%s::BIGINT, %s::BIGINT, '%s', '')`,
			`SELECT `+list("message_id", "participant_id", "recipient_type")+` FROM message_recipients`, 3),
		participants: export(`(%s::BIGINT, '%s', '%s', '%s', '%s')`,
			`SELECT `+list("id", "email_address", "domain", "display_name", "phone_number")+` FROM participants`, 5),
		sources: export(`(%s::BIGINT, '%s', '%s')`, `SELECT `+list("id", "identifier", "source_type")+` FROM sources`, 3),
		identifiers: export(`(%s::BIGINT, '%s', '%s', '%s', false)`,
			`SELECT `+list("participant_id", "identifier_type", "identifier_value", "display_value")+` FROM participant_identifiers`, 4),
		personNames: export(`(%s::BIGINT, %s::BIGINT, '%s')`, `SELECT `+list("pp.participant_id", "p.id", "p.display_name")+
			` FROM persons p JOIN person_participants pp ON pp.person_id = p.id`, 3),
		attachments:   export(`(%s::BIGINT, %s::BIGINT, 9::BIGINT, '%s')`, `SELECT `+list("id", "message_id", "filename")+` FROM attachments`, 3),
		conversations: export(`(%s::BIGINT, '', '', 'email')`, `SELECT `+list("id")+` FROM conversations`, 1),
	}
	messages, err := f.st.DB().QueryContext(t.Context(), `SELECT id, source_id, conversation_id, sent_at FROM messages`)
	require.NoError(t, err)
	defer func() { require.NoError(t, messages.Close()) }()
	for messages.Next() {
		var id, source, conversation int64
		var sent time.Time
		require.NoError(t, messages.Scan(&id, &source, &conversation, &sent))
		sent = sent.UTC()
		rows.messages = append(rows.messages, fmt.Sprintf(
			"(%d::BIGINT, %d::BIGINT, 'm%d', %d::BIGINT, 'Synthetic', 'Preview', TIMESTAMP '%s', 10::BIGINT, true, 1::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', true, %d, %d)",
			id, source, id, conversation, sent.Format("2006-01-02 15:04:05"), sent.Year(), int(sent.Month())))
	}
	require.NoError(t, messages.Err())
	clusters, err := f.st.ParticipantClusters(t.Context())
	require.NoError(t, err)
	for participant, canonical := range clusters {
		rows.clusters = append(rows.clusters, fmt.Sprintf(`(%d::BIGINT, %d::BIGINT)`, participant, canonical))
	}
	return rows
}

// participantIDsIn returns the participants that an answer names.
func participantIDsIn(t *testing.T, body string) map[int64]bool {
	t.Helper()
	found := map[int64]bool{}
	var add func(value any)
	add = func(value any) {
		switch value := value.(type) {
		case float64:
			found[int64(value)] = true
		case string:
			if id, err := strconv.ParseInt(value, 10, 64); err == nil {
				found[id] = true
			}
		case []any:
			for _, item := range value {
				add(item)
			}
		}
	}
	var walk func(value any)
	walk = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for name, field := range value {
				switch name {
				case "id", "key", "participant_id", "canonical_id", "member_ids", "participant_ids",
					"counterpart_participant_id", "participant_a", "participant_b":
					add(field)
				}
				walk(field)
			}
		case []any:
			for _, item := range value {
				walk(item)
			}
		}
	}
	var document any
	require.NoError(t, json.Unmarshal([]byte(body), &document), body)
	walk(document)
	return found
}

type participantRead struct{ method, path, body string }

func TestParticipantReadsShowTheVisibleSideOfALinkedIdentity(t *testing.T) {
	f := newLinkedScopeFixture(t)
	const familyRows = `{"filters":[{"dimension":"row_unit","values":["email_work_item"]}]}`
	reads := map[string]participantRead{
		"list":           {http.MethodPost, "/participants/search", `{"predicate":{}}`},
		"list by name":   {http.MethodPost, "/participants/search", `{"predicate":{},"identity_query":"plain"}`},
		"relationships":  {http.MethodPost, "/relationships", `{"show_all":true}`},
		"entry groups":   {http.MethodPost, "/explore/groups", `{"grouping":["participant"]}`},
		"entry group":    {http.MethodPost, "/explore/groups", `{"grouping":["participant"],"group_key":"` + itoa(f.second) + `"}`},
		"year group":     {http.MethodPost, "/explore/groups", `{"grouping":["message_type"],"group_key":"email"}`},
		"file groups":    {http.MethodPost, "/files/groups", `{"predicate":{},"grouping":["participant"]}`},
		"entries":        {http.MethodPost, "/explore", `{}`},
		"files":          {http.MethodPost, "/files/search", `{"predicate":{}}`},
		"completions":    {http.MethodPost, "/participants/completions", `{"query":"plain"}`},
		"detail first":   {http.MethodGet, "/participants/" + itoa(f.first), ""},
		"detail second":  {http.MethodGet, "/participants/" + itoa(f.second), ""},
		"summary first":  {http.MethodPost, "/participants/" + itoa(f.first) + "/summary", `{}`},
		"summary second": {http.MethodPost, "/participants/" + itoa(f.second) + "/summary", `{}`},
		"family first":   {http.MethodPost, "/participants/" + itoa(f.first) + "/summary", familyRows},
		"family second":  {http.MethodPost, "/participants/" + itoa(f.second) + "/summary", familyRows},
		"timeline":       {http.MethodPost, "/relationships/" + itoa(f.second) + "/timeline", `{}`},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			status, admin := f.send(t, routeScopeAdmin, read.method, "/api/v1"+read.path, read.body)
			require.Equal(t, http.StatusOK, status, admin)
			status, body := f.send(t, routeScopeLimited, read.method, "/api/v1"+read.path, read.body)
			require.Equal(t, http.StatusOK, status, body)
			assert.NotContains(strings.ToUpper(body), "CONCEALED")
			assert.NotContains(body, "+1555090")
			named := participantIDsIn(t, body)
			for _, id := range f.hidden() {
				assert.False(named[id], "%d: %s", id, body)
			}
			if name != "year group" && name != "files" {
				assert.True(named[f.first] || named[f.second], "the visible side stays: %s", body)
			}
			_, body = f.send(t, routeScopeEmpty, read.method, "/api/v1"+read.path, read.body)
			for _, marker := range []string{"CONCEALED", "PLAIN", "+1555"} {
				assert.NotContains(strings.ToUpper(body), marker)
			}
		})
	}
	// The administrator reads both sides, under the ID of the whole identity.
	_, body := f.send(t, routeScopeAdmin, http.MethodPost, "/api/v1/participants/search", `{"predicate":{}}`)
	for _, marker := range []string{"CONCEALEDCURATED", "+15550901", "+15550902", "CONCEALEDALONE"} {
		assert.Contains(t, body, marker)
	}
	named := participantIDsIn(t, body)
	assert.True(t, named[f.first] && named[f.hiddenOfSecond])
}

func TestParticipantQueriesMatchVisibleValuesOnly(t *testing.T) {
	f := newLinkedScopeFixture(t)
	for _, query := range []string{"concealedone", "concealedtwo", "concealedalone", "concealedcurated", "15550901", "15550902"} {
		for path, body := range map[string]string{
			"/participants/completions": `{"query":"` + query + `"}`,
			"/participants/search":      `{"predicate":{},"identity_query":"` + query + `"}`,
		} {
			t.Run(path+" "+query, func(t *testing.T) {
				type answer struct {
					Rows []struct{} `json:"rows"`
				}
				count := func(key string) int {
					status, response := f.send(t, key, http.MethodPost, "/api/v1"+path, body)
					require.Equal(t, http.StatusOK, status, response)
					var decoded answer
					require.NoError(t, json.Unmarshal([]byte(response), &decoded))
					return len(decoded.Rows)
				}
				assert.NotZero(t, count(routeScopeAdmin), "administrator")
				assert.Zero(t, count(routeScopeLimited), "limited user")
				assert.Zero(t, count(routeScopeEmpty), "user without a source")
			})
		}
	}
}

func TestWhollyVisibleIdentityKeepsItsCuratedName(t *testing.T) {
	f := newLinkedScopeFixture(t)
	for _, key := range []string{routeScopeAdmin, routeScopeLimited} {
		_, body := f.send(t, key, http.MethodPost, "/api/v1/participants/search", `{"predicate":{},"identity_query":"seenname"}`)
		assert.True(t, participantIDsIn(t, body)[f.seenPerson.participant], "%s: %s", key, body)
	}
}

func TestParticipantSearchRanksByVisibleActivity(t *testing.T) {
	f := newLinkedScopeFixture(t)
	const body = `{"predicate":{},"identity_query":"rank"}`
	_, answer := f.send(t, routeScopeLimited, http.MethodPost, "/api/v1/participants/search", body)
	quiet, busy := strings.Index(answer, "RANKQUIET"), strings.Index(answer, "RANKBUSY")
	require.True(t, quiet >= 0 && busy >= 0, answer)
	assert.Less(t, quiet, busy, "the visible message of quiet is more recent")
	_, answer = f.send(t, routeScopeLimited, http.MethodPost, "/api/v1/participants/completions", `{"query":"rank"}`)
	quiet, busy = strings.Index(answer, "RANKQUIET"), strings.Index(answer, "RANKBUSY")
	require.True(t, quiet >= 0 && busy >= 0, answer)
	assert.Less(t, quiet, busy, "completions")
}

func TestLinkedHiddenParticipantReadsLikeAMissingOne(t *testing.T) {
	f := newLinkedScopeFixture(t)
	const absent = 987654321
	filter := `{"filters":[{"dimension":"participant","values":["%"]}]`
	for name, read := range map[string]participantRead{
		"detail":              {http.MethodGet, "/participants/%", ""},
		"inboxes":             {http.MethodGet, "/participants/%/inboxes", ""},
		"summary":             {http.MethodPost, "/participants/%/summary", `{}`},
		"timeline":            {http.MethodPost, "/participants/%/timeline", `{}`},
		"files":               {http.MethodPost, "/participants/%/files/search", `{"predicate":{}}`},
		"relationship":        {http.MethodPost, "/relationships/%/timeline", `{}`},
		"calendar":            {http.MethodPost, "/relationships/%/calendar", `{"year":2026,"timezone":"UTC"}`},
		"explore filter":      {http.MethodPost, "/explore", filter + `}`},
		"groups filter":       {http.MethodPost, "/explore/groups", filter + `,"grouping":["participant"]}`},
		"group key":           {http.MethodPost, "/explore/groups", `{"grouping":["participant"],"group_key":"%"}`},
		"relationship filter": {http.MethodPost, "/relationships", filter + `,"show_all":true}`},
		"search filter":       {http.MethodPost, "/participants/search", `{"predicate":` + filter + `}}`},
		"second filter": {http.MethodPost, "/explore",
			`{"filters":[{"dimension":"source","values":["` + itoa(f.seen.id) + `"]},{"dimension":"participant","values":["` + itoa(f.second) + `"]},{"dimension":"participant","values":["%"]}]}`},
		"domain filter":      {http.MethodPost, "/domains/search", `{"predicate":` + filter + `}}`},
		"files filter":       {http.MethodPost, "/files/search", `{"predicate":` + filter + `}}`},
		"file groups filter": {http.MethodPost, "/files/groups", `{"predicate":` + filter + `},"grouping":["participant"]}`},
	} {
		t.Run(name, func(t *testing.T) {
			send := func(key string, id int64) (int, string) {
				fill := strings.NewReplacer("%", itoa(id))
				status, body := f.send(t, key, read.method, "/api/v1"+fill.Replace(read.path), fill.Replace(read.body))
				return status, strings.ReplaceAll(body, `"canonical_id":`+itoa(id)+`,`, `"canonical_id":`+itoa(absent)+`,`)
			}
			for _, key := range []string{routeScopeLimited, routeScopeEmpty} {
				wantStatus, wantBody := send(key, absent)
				require.Less(t, wantStatus, http.StatusInternalServerError, wantBody)
				for _, id := range f.hidden() {
					status, body := send(key, id)
					assert.Equal(t, wantStatus, status, "%s %d: %s", key, id, body)
					assert.Equal(t, wantBody, body, "%s %d", key, id)
				}
			}
			if name == "calendar" { // It needs an identity that is visible as a whole.
				return
			}
			_, missing := send(routeScopeLimited, absent)
			for _, id := range []int64{f.first, f.second} {
				_, body := send(routeScopeLimited, id)
				if name != "inboxes" { // The fixture has no chat source.
					assert.NotEqual(t, missing, body, "the visible side answers")
				}
			}
			_, missing = send(routeScopeAdmin, absent)
			_, body := send(routeScopeAdmin, f.hiddenOfFirst)
			if name != "group key" { // Groups use the ID of the whole identity.
				assert.NotEqual(t, missing, body, "administrator")
			}
		})
	}
}

func TestReferenceToALinkedHiddenParticipantHasNoLinks(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newLinkedScopeFixture(t)
	caller := func(role authz.Role, sources []int64) context.Context {
		return context.WithValue(t.Context(), requestSecurityContextKey{}, requestSecurity{
			auth: requestAuthentication{Principal: authz.Principal{Role: role, UserID: 1, VisibleSourceIDs: sources}},
		})
	}
	admin, limited, empty := caller(authz.RoleAdmin, nil), caller(authz.RoleViewer, []int64{f.seen.id}), caller(authz.RoleViewer, []int64{})
	pair := []int64{f.first, f.hiddenOfFirst}
	for name, test := range map[string]struct {
		ctx  context.Context
		id   int64
		want []int64
	}{
		"administrator": {admin, f.hiddenOfFirst, pair},
		// The messages of the pair stay limited to the visible sources.
		"visible side":   {limited, f.first, pair},
		"hidden side":    {limited, f.hiddenOfFirst, []int64{f.hiddenOfFirst}},
		"without source": {empty, f.first, []int64{f.first}},
	} {
		// Files, meetings and images use the first one, recordings the second.
		resolved, err := f.srv.resolveReference(test.ctx, f.srv.store,
			resolver.Reference{Kind: resolver.ReferenceParticipant, ID: test.id}, nil)
		require.NoError(err)
		assert.Equal(test.want, resolved.Scope.ParticipantIDs, name)
		scope, err := f.srv.participantScope(test.ctx, f.st, test.id, nil)
		require.NoError(err)
		assert.Equal(test.want, scope.ParticipantIDs, name)
	}
}
