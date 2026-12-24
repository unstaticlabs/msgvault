package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

const (
	scopedLimitedUser = "limited"
	scopedOtherUser   = "neighbor"
	scopedEmptyUser   = "empty"
	scopedAdmin       = "admin"
	// scopedOtherMarker is part of every name that only the other sources give.
	scopedOtherMarker = "ELSEWHERE"
)

// scopedArchive is a synthetic archive with two sources that the limited user
// reads and two that it does not. Its cache comes from the production builder.
type scopedArchive struct {
	st           *store.Store
	srv          *api.Server
	engine       *query.DuckDBEngine
	database     string
	cache        string
	participants map[string]int64
	people       map[string]int64

	own, ownChat, other, otherChat int64
	otherMessage                   int64
	meetings, otherMeetings        [2]int64
	messages                       int
}

var scopedArchiveNoon = time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)

// newScopedArchive builds the archive that every comparison shares. IDs do not
// depend on extra, which adds more data before the cache is built.
func newScopedArchive(t *testing.T, extra func(a *scopedArchive)) *scopedArchive {
	t.Helper()
	require := require.New(t)
	home := t.TempDir()
	a := &scopedArchive{
		participants: map[string]int64{}, people: map[string]int64{},
		database: filepath.Join(home, "msgvault.db"), cache: filepath.Join(home, "analytics"),
	}
	st, err := store.Open(a.database)
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.InitSchema())
	a.st = st
	source := func(kind, name string) int64 {
		source, err := st.GetOrCreateSource(kind, name)
		require.NoError(err)
		return source.ID
	}
	a.own, a.other = source("gmail", "own@example.test"), source("gmail", "other@example.test")
	a.ownChat, a.otherChat = source("whatsapp", "+15550000001"), source("whatsapp", "+15550000002")

	// The other participants get smaller and larger IDs than the ones they link
	// to, and IDs with another number of digits.
	for _, name := range []string{"O1", "V2", "V3", "O4", "V5", "V6", "V7", "O8", "V9", "V10", "O11", "V12", "ME"} {
		a.participant(t, name, "Name"+name)
	}
	day := func(days int) time.Time { return scopedArchiveNoon.AddDate(0, 0, -days) }
	first := a.message(t, a.own, "mail-a", "email_thread", "email", day(3), "ME", "V2", "V3", "V5", "V6", "V7", "V9", "V10", "V12")
	a.message(t, a.own, "mail-b", "email_thread", "email", day(5), "V3", "ME", "V12", "V6")
	a.message(t, a.own, "mail-c", "email_thread", "email", day(400), "ME", "V7", "V12")
	a.message(t, a.ownChat, "chat-a", "group_chat", "whatsapp", day(4), "V9", "ME", "V12", "V2")
	a.meetings[0] = a.message(t, a.own, "meeting-a", "meeting", "meeting_transcript", day(6), "ME", "V3", "V12")
	a.meetings[1] = a.message(t, a.own, "meeting-b", "meeting", "meeting_transcript", day(7), "ME", "V3", "V12", "V9")
	for _, account := range []int64{a.own, a.ownChat, a.other, a.otherChat} {
		require.NoError(st.AddAccountIdentity(account, "me@people.example.test", "manual"))
	}
	hash := strings.Repeat("ab", 32)
	require.NoError(st.UpsertAttachment(t.Context(), first, "plan.pdf", "application/pdf", "ab/"+hash, hash, 9))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET has_attachments = TRUE, attachment_count = 1 WHERE id = ?`, first)
	require.NoError(err)
	a.link(t, "V6", "V7")
	a.person(t, "V6", "Curated Six")
	a.otherMessage = a.message(t, a.other, "other-a", "email_thread", "email", day(10), "ME", "O1", "O4", "O8", "O11")
	a.otherMeetings[0] = a.message(t, a.other, "other-meeting-a", "meeting", "meeting_transcript", day(8), "ME", "O4", "O8")
	a.otherMeetings[1] = a.message(t, a.other, "other-meeting-b", "meeting", "meeting_transcript", day(9), "ME", "O4", "O8", "O1")
	if extra != nil {
		extra(a)
	}
	for user, sources := range map[string][]int64{
		scopedLimitedUser: {a.own, a.ownChat}, scopedOtherUser: {a.other, a.otherChat}, scopedEmptyUser: {},
	} {
		address := user + "@users.example.test"
		account, err := st.RecordUserLogin(t.Context(), store.UserLogin{
			Issuer: "https://idp.example.test", Subject: address, Email: address, Role: "member",
		})
		require.NoError(err)
		require.NoError(st.SetUserSources(t.Context(), account.ID, sources))
	}
	a.serve(t, home)
	return a
}

func (a *scopedArchive) participant(t *testing.T, name, display string) {
	t.Helper()
	id, err := a.st.EnsureParticipant(strings.ToLower(name)+"@people.example.test", display, "people.example.test")
	require.NoError(t, err)
	a.participants[name] = id
}

func (a *scopedArchive) message(
	t *testing.T, source int64, conversation, conversationType, messageType string, sent time.Time, from string, to ...string,
) int64 {
	t.Helper()
	require := require.New(t)
	a.messages++
	thread, err := a.st.EnsureConversationWithType(source, conversation, conversationType, "Subject "+conversation)
	require.NoError(err)
	id, err := a.st.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: source, ConversationID: thread, SourceMessageID: fmt.Sprintf("%s-%d", conversation, a.messages),
		MessageType: messageType, SentAt: sql.NullTime{Time: sent, Valid: true}, IsFromMe: from == "ME", SizeEstimate: 10,
		Subject:  sql.NullString{String: "Subject " + conversation, Valid: true},
		SenderID: sql.NullInt64{Int64: a.participants[from], Valid: true},
	})
	require.NoError(err)
	ids := make([]int64, len(to))
	for i, name := range to {
		ids[i] = a.participants[name]
	}
	require.NoError(a.st.ReplaceMessageRecipients(id, "from", []int64{a.participants[from]}, []string{""}))
	require.NoError(a.st.ReplaceMessageRecipients(id, "to", ids, make([]string, len(ids))))
	if conversationType != "email_thread" {
		for _, member := range slices.Concat(ids, []int64{a.participants[from]}) {
			require.NoError(a.st.EnsureConversationParticipant(thread, member, "member"))
		}
	}
	return id
}

func (a *scopedArchive) link(t *testing.T, left, right string) {
	t.Helper()
	_, err := a.st.LinkParticipants(a.participants[left], a.participants[right])
	require.NoError(t, err)
}

func (a *scopedArchive) person(t *testing.T, participant, name string) *store.Person {
	t.Helper()
	person, _, err := a.st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), a.participants[participant], new(name))
	require.NoError(t, err)
	a.people[participant] = person.ID
	return person
}

func (a *scopedArchive) serve(t *testing.T, home string) {
	t.Helper()
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = home, home
	cfg.Server.APIKey = scopedAdmin
	cfg.Server.AuthRateLimitRPS = new(0.0)
	for _, user := range []string{scopedLimitedUser, scopedOtherUser, scopedEmptyUser} {
		cfg.Auth.APIKeys = append(cfg.Auth.APIKeys,
			config.APIKeyConfig{Name: user, Key: user, Role: "member", User: user + "@users.example.test"})
	}
	_, err := buildCache(t.Context(), a.database, a.cache, true)
	require.NoError(err)
	engine, err := query.NewDuckDBEngine(t.Context(), a.cache, a.database, a.st.DB())
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	a.engine = engine
	a.srv = api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: &storeAPIAdapter{store: a.st}, UserStore: a.st, Engine: engine,
		OperationHistoryReader: a.st, SavedViewStore: a.st, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { _ = a.srv.Shutdown(context.WithoutCancel(t.Context())) })
	a.srv.SetAnalyticsEngine(engine, api.AnalyticsModeDuckDB)
}

// ask sends one read, written as "METHOD /path body".
func (a *scopedArchive) ask(t *testing.T, user, read string) (int, string) {
	t.Helper()
	parts := strings.SplitN(read, " ", 3)
	body := ""
	if len(parts) == 3 {
		body = parts[2]
	}
	request := httptest.NewRequestWithContext(t.Context(), parts[0], "/api/v1"+parts[1], strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+user)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	a.srv.Router().ServeHTTP(response, request)
	return response.Code, response.Body.String()
}

// scopedVolatile matches the values that differ between two builds of the same
// archive.
var scopedVolatile = regexp.MustCompile(`"(archive_uid|cache_revision|identity_revision|candidate_snapshot_id|created_at|updated_at|vcard_uid|person_uid|uid|next_cursor|as_of)":("[^"]*"|[0-9]+)`)

func scopedAnswer(body string) string {
	return scopedVolatile.ReplaceAllString(body, `"$1":0`)
}

// scopedReads lists reads of participants, people, explore, files and
// relationships, by group.
func (a *scopedArchive) scopedReads() map[string][]string {
	reads := map[string][]string{
		"lists": {
			`POST /participants/search {"predicate":{}}`, `POST /relationships {}`, `POST /relationships {"show_all":true}`,
			`POST /explore {}`, `POST /domains/search {"predicate":{}}`, `POST /files/search {"predicate":{}}`,
			`GET /people`, `GET /people/directory`, `GET /people/tiers`, `GET /organizations`, `GET /identity/match-candidates`,
			`GET /person-relationship-reviews`, `GET /operations/runs`, `GET /stats`, `GET /messages`,
			`GET /days/` + scopedArchiveNoon.AddDate(0, 0, -3).Format(time.DateOnly),
			`GET /aggregates?view_type=senders`, `GET /aggregates?view_type=sender_names`,
			`GET /aggregates?view_type=recipients`, `GET /aggregates?view_type=recipient_names`, `GET /aggregates?view_type=domains`,
			`POST /explore/groups {"grouping":["domain"],"group_key":"people.example.test"}`,
			`POST /explore/groups {"grouping":["message_type"],"group_key":"email"}`,
		},
	}
	for _, name := range []string{"V2", "V7", "V9"} {
		reads["calendar"] = append(reads["calendar"], fmt.Sprintf(`POST /relationships/%d/calendar {"year":%d,"timezone":"UTC"}`,
			a.participants[name], scopedArchiveNoon.AddDate(0, 0, -7).Year()))
	}
	for _, direction := range []string{"asc", "desc"} {
		for _, field := range []string{"activity_count", "display_label"} {
			reads["order"] = append(reads["order"],
				fmt.Sprintf(`POST /participants/search {"predicate":{},"limit":3,"sort":{"field":%q,"direction":%q}}`, field, direction))
		}
		for _, field := range []string{"key", "count", "estimated_bytes", "latest_at"} {
			for _, limit := range []int{0, 1, 3} {
				sort := fmt.Sprintf(`"grouping":["participant"],"limit":%d,"sort":[{"field":%q,"direction":%q}]}`, limit, field, direction)
				reads["order"] = append(reads["order"], `POST /explore/groups {`+sort, `POST /files/groups {"predicate":{},`+sort)
			}
			reads["order"] = append(reads["order"], fmt.Sprintf(
				`POST /explore/groups {"filters":[{"dimension":"row_unit","values":["email_work_item"]}],"grouping":["participant"],"sort":[{"field":%q,"direction":%q}]}`, field, direction))
		}
	}
	for _, text := range []string{"name", "elsewhere", "curated", "o1@", "people.example", "six"} {
		reads["search"] = append(reads["search"],
			`POST /participants/search {"predicate":{},"identity_query":"`+text+`"}`, `POST /participants/completions {"query":"`+text+`"}`,
			`POST /domains/search {"predicate":{},"identity_query":"`+text+`"}`,
			`GET /people/contact-candidates?query=`+text, `GET /people/directory?q=`+text,
			`GET /search?q=`+text, `GET /search/fast?q=from:`+text, `GET /search/fast?q=to:`+text)
	}
	for _, name := range []string{"O1", "V3", "O4", "V6", "V7", "V10", "V12"} {
		for _, read := range []string{
			`GET /participants/%`, `GET /participants/%/inboxes`, `POST /participants/%/summary {}`, `POST /participants/%/timeline {}`,
			`POST /participants/%/files/search {"predicate":{}}`, `POST /relationships/%/timeline {}`,
			`POST /relationships {"filters":[{"dimension":"participant","values":["%"]}],"show_all":true}`,
			`POST /explore {"filters":[{"dimension":"participant","values":["%"]}]}`,
			`POST /explore/groups {"filters":[{"dimension":"participant","values":["%"]}],"grouping":["participant"],"sort":[{"field":"key","direction":"asc"}]}`,
			`POST /explore/groups {"grouping":["participant"],"group_key":"%"}`,
			`POST /files/groups {"predicate":{"filters":[{"dimension":"participant","values":["%"]}]},"grouping":["participant"]}`,
			`POST /files/search {"predicate":{"filters":[{"dimension":"participant","values":["%"]}]}}`,
			`POST /participants/search {"predicate":{"filters":[{"dimension":"participant","values":["%"]}]}}`,
			`POST /domains/search {"predicate":{"filters":[{"dimension":"participant","values":["%"]}]}}`,
			`POST /meetings/metrics {"scope":{"participant_id":%}}`,
		} {
			reads["participant"] = append(reads["participant"], strings.ReplaceAll(read, "%", strconv.FormatInt(a.participants[name], 10)))
		}
	}
	for person := range 5 {
		for _, read := range []string{"", "/profile", "/network", "/identities", "/contact-state", "/days", "/relationships"} {
			reads["person"] = append(reads["person"], fmt.Sprintf("GET /people/%d%s", person+1, read))
		}
	}
	return reads
}

// TestOtherSourcesDoNotChangeWhatALimitedUserReads compares two archives that
// differ only in what the other sources hold: names, links, people and mail.
func TestOtherSourcesDoNotChangeWhatALimitedUserReads(t *testing.T) {
	plain := newScopedArchive(t, nil)
	full := newScopedArchive(t, func(a *scopedArchive) {
		for _, name := range []string{"O1", "O4", "O8", "O11"} {
			_, err := a.st.DB().ExecContext(t.Context(), `UPDATE participants SET display_name = ? WHERE id = ?`, scopedOtherMarker+name, a.participants[name])
			require.NoError(t, err)
		}
		// Linked identities get a name inside the cache that the user does not see.
		a.link(t, "O1", "V12")
		a.link(t, "O4", "V3")
		a.link(t, "O11", "V10")
		for _, name := range []string{"O1", "V3", "O8"} {
			a.person(t, name, scopedOtherMarker+" person "+name)
		}
		// This person joins two participants without a link between them.
		joined := a.person(t, "V5", scopedOtherMarker+" person V5")
		_, err := a.st.DB().ExecContext(t.Context(), `INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)`, joined.ID, a.participants["O11"])
		require.NoError(t, err)
		for i := range 6 {
			sent := scopedArchiveNoon.AddDate(0, 0, -i)
			a.message(t, a.other, fmt.Sprintf("other-b%d", i), "email_thread", "email", sent, "ME", "O1", "O4", "O8", "O11")
			a.message(t, a.other, fmt.Sprintf("other-c%d", i), "email_thread", "email", sent.AddDate(-2, 0, 0), "O4", "ME", "O1")
		}
		a.message(t, a.otherChat, "other-chat", "group_chat", "whatsapp", scopedArchiveNoon, "O1", "ME", "O4", "O8")
		a.joinMeetings(t, a.other, a.meetings, "O1", "O4")
		// The accounts of the other sources belong to a correspondent.
		for _, account := range []int64{a.other, a.otherChat} {
			require.NoError(t, a.st.AddAccountIdentity(account, "v2@people.example.test", "manual"))
		}
	})
	require.Equal(t, plain.participants, full.participants)
	_, admin := full.ask(t, scopedAdmin, `POST /participants/search {"predicate":{}}`)
	require.Contains(t, admin, scopedOtherMarker)

	for group, reads := range plain.scopedReads() {
		for _, user := range []string{scopedLimitedUser, scopedEmptyUser} {
			t.Run(group+" "+user, func(t *testing.T) {
				for _, read := range reads {
					wantStatus, want := plain.ask(t, user, read)
					status, got := full.ask(t, user, read)
					require.Contains(t, []int{http.StatusOK, http.StatusNotFound}, wantStatus, "%s: %s", read, want)
					assert.Equal(t, wantStatus, status, read)
					assert.Equal(t, scopedAnswer(want), scopedAnswer(got), read)
				}
			})
		}
	}
}

// TestCuratedNamesFollowTheArchiveStore ties a curated person to another source
// in ways that the cache does not hold. The store decides on the name.
func TestCuratedNamesFollowTheArchiveStore(t *testing.T) {
	traces := map[string]func(t *testing.T, a *scopedArchive, person *store.Person){
		"merged person": func(t *testing.T, a *scopedArchive, person *store.Person) {
			t.Helper()
			survivor := a.person(t, "O8", "Survivor")
			_, err := a.st.MergePersonsContext(t.Context(), store.PersonMergeRequest{
				SurvivorID: survivor.ID, AbsorbedID: person.ID, ExpectedSurvivorRevision: survivor.Revision,
				ExpectedAbsorbedRevision: person.Revision, IdempotencyKey: "merge", Actor: "user",
			})
			require.NoError(t, err)
		},
		"reaction": func(t *testing.T, a *scopedArchive, _ *store.Person) {
			t.Helper()
			require.NoError(t, a.st.UpsertReaction(t.Context(), a.otherMessage, a.participants["V5"], "emoji", "x", scopedArchiveNoon))
		},
		"contact observation": func(t *testing.T, a *scopedArchive, _ *store.Person) {
			t.Helper()
			_, err := a.st.RecordContactObservationContext(t.Context(), a.participants["V5"], store.ParticipantContactObservationInput{
				SourceID: &a.other, AddressKind: store.ContactAddressDisplayName, OriginalValue: "Synthetic",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
			})
			require.NoError(t, err)
		},
		"sweep journal": func(t *testing.T, a *scopedArchive, person *store.Person) {
			t.Helper()
			_, err := a.st.DB().ExecContext(t.Context(), `INSERT INTO person_sweep_changes
				(sequence, person_id, source_lane, change_kind, source_id, recorded_at)
				VALUES (900001, ?, 'conversation_text', 'upsert', ?, '2026-01-01T00:00:00Z')`, person.ID, a.other)
			require.NoError(t, err)
		},
		"conversation member": func(t *testing.T, a *scopedArchive, _ *store.Person) {
			t.Helper()
			id := a.message(t, a.otherChat, "other-room", "group_chat", "whatsapp", scopedArchiveNoon, "ME", "O8")
			_, err := a.st.DB().ExecContext(t.Context(), `INSERT INTO conversation_participants (conversation_id, participant_id, role)
				SELECT conversation_id, ?, 'member' FROM messages WHERE id = ?`, a.participants["V5"], id)
			require.NoError(t, err)
		},
	}
	curatedReads := func(a *scopedArchive) []string {
		five := strconv.FormatInt(a.participants["V5"], 10)
		return []string{
			`GET /participants/` + five, `POST /participants/` + five + `/summary {}`,
			`POST /participants/search {"predicate":{}}`, `POST /relationships {"show_all":true}`,
			`POST /participants/completions {"query":"v5@"}`,
			`POST /explore/groups {"grouping":["participant"]}`, `POST /explore/groups {"grouping":["participant"],"group_key":"` + five + `"}`,
			`POST /files/groups {"predicate":{},"grouping":["participant"]}`,
		}
	}
	searches := []string{
		`POST /participants/search {"predicate":{},"identity_query":"marigold"}`,
		`POST /participants/completions {"query":"marigold"}`,
		`GET /people/directory?q=marigold`,
	}
	build := func(t *testing.T, trace func(t *testing.T, a *scopedArchive, person *store.Person)) *scopedArchive {
		t.Helper()
		return newScopedArchive(t, func(a *scopedArchive) {
			person := a.person(t, "V5", "Marigold")
			if trace != nil {
				trace(t, a, person)
			}
		})
	}
	t.Run("own source only", func(t *testing.T) {
		a := build(t, nil)
		for _, read := range append(curatedReads(a), searches...) {
			_, body := a.ask(t, scopedLimitedUser, read)
			assert.Contains(t, body, "Marigold", read)
		}
	})
	for name, trace := range traces {
		t.Run(name, func(t *testing.T) {
			a := build(t, trace)
			for _, read := range curatedReads(a) {
				status, body := a.ask(t, scopedLimitedUser, read)
				assert.Equal(t, http.StatusOK, status, read)
				assert.Contains(t, body, "NameV5", read)
				assert.NotContains(t, body, "Marigold", read)
			}
			for _, read := range searches {
				_, body := a.ask(t, scopedLimitedUser, read)
				assert.NotContains(t, body, "V5", read)
				assert.NotContains(t, body, "Marigold", read)
			}
		})
	}
}

// TestCacheEvidenceLimitsCuratedNames checks the rule of the cache alone: a
// name needs it even when the store admits every person.
func TestCacheEvidenceLimitsCuratedNames(t *testing.T) {
	everyone := func(_ context.Context, ids []int64) (map[int64]bool, error) {
		admitted := map[int64]bool{}
		for _, id := range ids {
			admitted[id] = true
		}
		return admitted, nil
	}
	for name, test := range map[string]struct {
		trace func(t *testing.T, a *scopedArchive)
		store query.PeopleVisibility
		found bool
	}{
		"own source only":   {store: everyone, found: true},
		"no store decision": {},
		"message elsewhere": {store: everyone, trace: func(t *testing.T, a *scopedArchive) {
			t.Helper()
			a.message(t, a.other, "other-b", "email_thread", "email", scopedArchiveNoon, "ME", "V5")
		}},
		"conversation elsewhere": {store: everyone, trace: func(t *testing.T, a *scopedArchive) {
			t.Helper()
			id := a.message(t, a.otherChat, "other-room", "group_chat", "whatsapp", scopedArchiveNoon, "ME", "O8")
			_, err := a.st.DB().ExecContext(t.Context(), `INSERT INTO conversation_participants (conversation_id, participant_id, role)
				SELECT conversation_id, ?, 'member' FROM messages WHERE id = ?`, a.participants["V5"], id)
			require.NoError(t, err)
		}},
		"linked participant elsewhere": {store: everyone, trace: func(t *testing.T, a *scopedArchive) {
			t.Helper()
			a.link(t, "V5", "O8")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			a := newScopedArchive(t, func(a *scopedArchive) {
				a.person(t, "V5", "Marigold")
				if test.trace != nil {
					test.trace(t, a)
				}
			})
			people, ok := query.NewScopedEngineWithPeople(a.engine, []int64{a.own, a.ownChat}, test.store, nil).(query.PeopleAnalyzer)
			require.True(t, ok)
			found, err := people.SearchPeople(t.Context(), query.PersonSearchRequest{Query: "marigold"})
			require.NoError(t, err)
			assert.Len(t, found.Rows, map[bool]int{true: 1}[test.found])
			person, err := people.GetPerson(t.Context(), a.participants["V5"], query.Context{}, nil)
			require.NoError(t, err)
			assert.Equal(t, map[bool]string{true: "Marigold", false: "NameV5"}[test.found], person.DisplayLabel)
		})
	}
}

// joinMeetings adds a copy of a meeting to one source and links two meetings of
// the other sources with it.
func (a *scopedArchive) joinMeetings(t *testing.T, source int64, meetings [2]int64, to ...string) {
	t.Helper()
	note := func(id int64) store.MeetingLinkRef {
		return store.MeetingLinkRef{Kind: "msg", MessageID: id}
	}
	copied := a.message(t, source, "joining-meeting", "meeting", "meeting_transcript", scopedArchiveNoon, "ME", to...)
	for _, meeting := range meetings {
		_, err := a.st.DecideMeetingLinkContext(t.Context(), note(meeting), note(copied), "link")
		require.NoError(t, err)
	}
}

// tools opens an MCP session of one user, with the options that the command
// builds for a daemon.
func (a *scopedArchive) tools(t *testing.T, user string) func(name string, arguments map[string]any) string {
	t.Helper()
	require := require.New(t)
	daemon := httptest.NewServer(a.srv.Router())
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, APIKey: user, AllowInsecure: true, Context: t.Context()})
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	handler, closeHandler := mcpserver.NewHTTPHandler(daemonMCPServeOptions(t.Context(), client, &invocation{}), mcpserver.HTTPOptions{})
	t.Cleanup(closeHandler)
	listener := httptest.NewServer(handler)
	t.Cleanup(listener.Close)
	sdk := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "people-fixture", Version: "1"}, nil)
	session, err := sdk.Connect(t.Context(), &sdkmcp.StreamableClientTransport{Endpoint: listener.URL}, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = session.Close() })
	return func(name string, arguments map[string]any) string {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: arguments})
		require.NoError(err, "%s %v", name, arguments)
		content, err := json.Marshal(result.Content)
		require.NoError(err)
		return strings.ReplaceAll(string(content), `\"`, `"`)
	}
}

// TestPeopleValuesCompareTheVisibleSources adds data to the sources of one user
// and reads the values of the other user, through HTTP and MCP.
func TestPeopleValuesCompareTheVisibleSources(t *testing.T) {
	addTo := func(sources func(a *scopedArchive) [2]int64, address, own string, meetings func(a *scopedArchive) [2]int64, people ...string) *scopedArchive {
		return newScopedArchive(t, func(a *scopedArchive) {
			for _, source := range sources(a) {
				require.NoError(t, a.st.AddAccountIdentity(source, address, "manual"))
				require.NoError(t, a.st.AddAccountIdentity(source, own, "manual"))
			}
			for i := range 4 {
				a.message(t, sources(a)[0], fmt.Sprintf("added-%d", i), "email_thread", "email", scopedArchiveNoon.AddDate(0, 0, -i), "ME", people...)
			}
			a.joinMeetings(t, sources(a)[0], meetings(a), people...)
		})
	}
	plain := newScopedArchive(t, nil)
	users := map[string]struct {
		people  []string
		changed *scopedArchive
	}{
		scopedLimitedUser: {[]string{"V2", "V3", "V7", "V9", "V12", "ME"}, addTo(
			func(a *scopedArchive) [2]int64 { return [2]int64{a.other, a.otherChat} }, "v3@people.example.test", "o8@people.example.test",
			func(a *scopedArchive) [2]int64 { return a.meetings }, "O1", "O4")},
		scopedOtherUser: {[]string{"O1", "O4", "O8", "O11", "ME"}, addTo(
			func(a *scopedArchive) [2]int64 { return [2]int64{a.own, a.ownChat} }, "o4@people.example.test", "v12@people.example.test",
			func(a *scopedArchive) [2]int64 { return a.otherMeetings }, "V2", "V5")},
	}
	calendar := func(a *scopedArchive, name string) string {
		return fmt.Sprintf(`POST /relationships/%d/calendar {"year":%d}`, a.participants[name], scopedArchiveNoon.Year())
	}
	for user, test := range users {
		t.Run(user, func(t *testing.T) {
			before, after := plain.tools(t, user), test.changed.tools(t, user)
			compare := func(want, got, read string) {
				assert.Equal(t, scopedAnswer(want), scopedAnswer(got), read)
				assert.NotContains(t, got, "internal server error", read)
			}
			var scores int
			reads := []string{`POST /participants/search {"predicate":{}}`, `POST /participants/search {"predicate":{},"identity_query":"name"}`}
			for _, name := range test.people {
				id := plain.participants[name]
				reads = append(reads, calendar(plain, name), fmt.Sprintf("GET /participants/%d", id), fmt.Sprintf("POST /participants/%d/summary {}", id))
				arguments := map[string]any{"participant_id": id}
				want := before(mcpserver.ToolGetPersonRelationship, arguments)
				compare(want, after(mcpserver.ToolGetPersonRelationship, arguments), "relationship of "+name)
				scores += strings.Count(want, `"population":`)
			}
			assert.Positive(t, scores)
			for _, read := range reads {
				status, want := plain.ask(t, user, read)
				gotStatus, got := test.changed.ask(t, user, read)
				assert.Equal(t, status, gotStatus, read)
				compare(want, got, read)
			}
			arguments := map[string]any{"query": "name"}
			compare(before(mcpserver.ToolSearchPeople, arguments), after(mcpserver.ToolSearchPeople, arguments), "search")
		})
	}

	t.Run("own addresses", func(t *testing.T) {
		// The added address of a visible source makes its identity the owner.
		for user, own := range map[string]struct{ changed, address, person string }{
			scopedOtherUser: {scopedLimitedUser, "O8", "O1"}, scopedLimitedUser: {scopedOtherUser, "V12", "V9"},
		} {
			changed := users[own.changed].changed
			status, body := plain.ask(t, user, calendar(plain, own.address))
			assert.Equal(t, http.StatusOK, status, body)
			status, body = changed.ask(t, user, calendar(changed, own.address))
			assert.Equal(t, http.StatusNotFound, status, body)
			status, body = changed.ask(t, user, calendar(changed, own.person))
			assert.Equal(t, http.StatusOK, status, body)
			answer := changed.tools(t, user)(mcpserver.ToolGetPersonRelationship, map[string]any{"participant_id": changed.participants[own.address]})
			assert.Contains(t, answer, "participant_not_found: this contact has no relationship calendar")
		}
	})
}

// TestMeetingsFollowTheVisibleChoices matches three transcripts of one meeting
// and then changes what the user knows about them from another source.
func TestMeetingsFollowTheVisibleChoices(t *testing.T) {
	build := func(decide func(a *scopedArchive, copies [3]int64)) *scopedArchive {
		return newScopedArchive(t, func(a *scopedArchive) {
			when := scopedArchiveNoon.AddDate(0, 0, -2)
			raw := fmt.Sprintf(`{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"copy@example.test","startsAt":%q}}`, when.Format(time.RFC3339))
			var copies [3]int64
			to := [3][]string{{"V5"}, {"V2", "V5"}, {"V2", "V5"}}
			for i, source := range []int64{a.other, a.own, a.ownChat} {
				copies[i] = a.message(t, source, fmt.Sprintf("copy-%d", i), "meeting", "meeting_transcript", when, "ME", to[i]...)
				require.NoError(t, a.st.UpsertMessageRawWithFormat(copies[i], []byte(raw), "twenty_json"))
			}
			if decide != nil {
				decide(a, copies)
			}
		})
	}
	choose := func(a *scopedArchive, left, right int64, decision string) {
		_, err := a.st.DecideMeetingLinkContext(t.Context(), store.MeetingLinkRef{Kind: "msg", MessageID: left}, store.MeetingLinkRef{Kind: "msg", MessageID: right}, decision)
		require.NoError(t, err)
	}
	plain := build(nil)
	five := plain.participants["V5"]
	reads := []string{
		`POST /participants/search {"predicate":{}}`, `POST /participants/search {"predicate":{},"identity_query":"namev5"}`,
		fmt.Sprintf("GET /participants/%d", five), fmt.Sprintf("POST /participants/%d/summary {}", five),
		`POST /relationships {"show_all":true}`,
		// The other source does not mention this person, so the calendar is whole.
		fmt.Sprintf(`POST /relationships/%d/calendar {"year":%d}`, plain.participants["V2"], scopedArchiveNoon.Year()),
	}
	relationship := map[string]any{"participant_id": plain.participants["V2"]}
	for name, decide := range map[string]func(a *scopedArchive, copies [3]int64){
		"split from one copy": func(a *scopedArchive, copies [3]int64) { choose(a, copies[0], copies[1], "unlink") },
		"split from two copies": func(a *scopedArchive, copies [3]int64) {
			choose(a, copies[0], copies[1], "unlink")
			choose(a, copies[0], copies[2], "unlink")
		},
		"join to another meeting": func(a *scopedArchive, copies [3]int64) {
			choose(a, copies[0], a.meetings[0], "link")
			choose(a, copies[0], copies[1], "link")
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := build(decide)
			for _, read := range reads {
				status, want := plain.ask(t, scopedLimitedUser, read)
				require.Equal(t, http.StatusOK, status, read)
				status, got := changed.ask(t, scopedLimitedUser, read)
				assert.Equal(t, http.StatusOK, status, read)
				assert.Equal(t, scopedAnswer(want), scopedAnswer(got), read)
			}
			assert.Equal(t, scopedAnswer(plain.tools(t, scopedLimitedUser)(mcpserver.ToolGetPersonRelationship, relationship)),
				scopedAnswer(changed.tools(t, scopedLimitedUser)(mcpserver.ToolGetPersonRelationship, relationship)))
		})
	}
	t.Run("own split", func(t *testing.T) {
		// A choice between two visible copies counts.
		own := build(func(a *scopedArchive, copies [3]int64) { choose(a, copies[1], copies[2], "unlink") })
		_, before := plain.ask(t, scopedLimitedUser, reads[2])
		_, after := own.ask(t, scopedLimitedUser, reads[2])
		assert.Contains(t, before, `"meeting_count":1,`)
		assert.Contains(t, after, `"meeting_count":2,`)
	})
}
