package api

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/personsearch"
	"go.kenn.io/msgvault/internal/vector/visual"
)

// peopleScopeFixture adds people to the two sources: one person each source
// alone mentions, and one that both mention.
type peopleScopeFixture struct {
	routeScopeFixture

	seenPerson, unseenPerson, sharedPerson peopleScopePerson
	seenJob, unseenJob, sharedJob          int64
	hiddenLink                             int64
	seenMatch, unseenMatch, sharedMatch    int64
	hiddenNote                             int64
	ownMerge, ownRevision                  int64
}

type peopleScopePerson struct {
	id, participant, organization int64
	uid                           string
}

const (
	scopeDay = "2026-05-04"
	// SHARED marks what a limited user must not read of a person or an
	// organization that a hidden source also mentions.
	sharedMarker = "SHARED"
)

func newPeopleScopeFixture(t *testing.T) peopleScopeFixture {
	t.Helper()
	require := require.New(t)
	f := peopleScopeFixture{routeScopeFixture: newRouteScopeFixture(t)}
	ctx := t.Context()
	f.srv.operationHistoryReader = f.st
	defaults := config.NewDefaultConfig()
	f.srv.cfg.People, f.srv.cfg.Activity = defaults.People, defaults.Activity

	participant := func(marker string, messages ...int64) int64 {
		id, err := f.st.EnsureParticipant(strings.ToLower(marker)+"@people.example.test", marker+"NAME", "people.example.test")
		require.NoError(err)
		for _, message := range messages {
			require.NoError(f.st.ReplaceMessageRecipients(message, "x-"+strings.ToLower(marker), []int64{id}, []string{marker + "NAME"}))
		}
		return id
	}
	person := func(marker string, messages ...int64) (peopleScopePerson, int64) {
		id := participant(marker, messages...)
		created, _, err := f.st.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, new(marker+"NAME"))
		require.NoError(err)
		organization, err := f.st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: marker + "ORG", Kind: store.OrganizationKindCompany})
		require.NoError(err)
		title := marker + "TITLE"
		job, err := f.st.AddEmploymentContext(ctx, store.EmploymentInput{
			PersonID: created.ID, OrganizationID: organization.ID, Title: &title, Source: store.ProvenanceUser,
		})
		require.NoError(err)
		return peopleScopePerson{id: created.ID, participant: id, organization: organization.ID, uid: created.VCardUID}, job.ID
	}
	f.seenPerson, f.seenJob = person("SEEN", f.seen.message)
	f.unseenPerson, f.unseenJob = person("UNSEEN", f.unseen.message)
	f.sharedPerson, f.sharedJob = person(sharedMarker, f.seen.message, f.unseen.message)

	link, err := f.st.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: f.seenPerson.id, TargetPersonID: f.unseenPerson.id, TypeSlug: "friend", Source: store.ProvenanceUser, Actor: "user",
	})
	require.NoError(err)
	f.hiddenLink = link.ID

	match := func(marker string, source int64, message int64, person int64) int64 {
		left := participant(marker+"LEFT", message)
		value := marker + "MATCH"
		candidate, _, err := f.st.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
			LeftKind: store.IdentityMatchParticipant, LeftID: left,
			RightKind: store.IdentityMatchPerson, RightID: person,
			Basis: store.IdentityMatchStableProviderID, NormalizedValue: &value,
			State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
		})
		require.NoError(err)
		_, err = f.st.DB().ExecContext(ctx, f.st.Rebind(
			`INSERT INTO identity_match_candidate_sources (candidate_id, source_id) VALUES (?, ?)`), candidate.ID, source)
		require.NoError(err)
		return candidate.ID
	}
	f.seenMatch = match("SEEN", f.seen.id, f.seen.message, f.seenPerson.id)
	f.unseenMatch = match("UNSEEN", f.unseen.id, f.unseen.message, f.unseenPerson.id)
	// Drawn from the visible source, but one side is a person the other also mentions.
	f.sharedMatch = match(sharedMarker, f.seen.id, f.seen.message, f.sharedPerson.id)

	for marker, id := range map[string]int64{"SEEN": f.seenPerson.id, "UNSEEN": f.unseenPerson.id} {
		note, err := f.st.CreateDailyNoteEntryContext(ctx, store.DailyNoteEntryInput{
			LocalDate: scopeDay, Body: marker + "NOTE", Author: "user", PersonIDs: []int64{id},
		})
		require.NoError(err)
		if marker == "UNSEEN" {
			f.hiddenNote = note.ID
		}
	}
	return f
}

func (f peopleScopeFixture) send(t *testing.T, key, method, path, body string) (int, string) {
	t.Helper()
	response := performSessionRequest(t, f.srv, method, path, []byte(body), withKey(key), false)
	return response.Code, response.Body.String()
}

// pathsOf expands % to each path below a record.
func pathsOf(base string, id int64, suffixes ...string) []string {
	paths := make([]string, len(suffixes))
	for i, suffix := range suffixes {
		paths[i] = "/api/v1/" + base + "/" + itoa(id) + suffix
	}
	return paths
}

func personReads(id int64) []string {
	return pathsOf("people", id, "", "/attributes", "/contact-state", "/days", "/days/"+scopeDay, "/employments",
		"/fact-claims", "/fact-decisions", "/fact-evidence", "/fact-evidence-status-events", "/fact-pins",
		"/network", "/profile", "/profile/history", "/relationships", "/tier", "/tracking")
}

func (f peopleScopeFixture) recordReads(person peopleScopePerson, job, match int64) []string {
	paths := append(personReads(person.id), pathsOf("organizations", person.organization, "", "/attributes", "/employments", "/history")...)
	paths = append(paths, pathsOf("employments", job, "")...)
	paths = append(paths, "/api/v1/people/by-uid?uid="+person.uid, "/api/v1/people/messaging-routes?person_uid="+person.uid)
	return append(paths, pathsOf("identity/match-candidates", match, "")...)
}

func TestLimitedUsersReadPeopleRecordsOfTheirSourcesOnly(t *testing.T) {
	f := newPeopleScopeFixture(t)
	hidden := slices.Concat(
		f.recordReads(f.unseenPerson, f.unseenJob, f.unseenMatch),
		f.recordReads(f.sharedPerson, f.sharedJob, f.sharedMatch),
		pathsOf("person-relationships", f.hiddenLink, ""),
	)
	for _, path := range hidden {
		t.Run("hidden "+path, func(t *testing.T) {
			assert := assert.New(t)
			status, body := f.get(t, routeScopeAdmin, path)
			assert.Equal(http.StatusOK, status, "administrator: %s", body)
			for _, key := range []string{routeScopeLimited, routeScopeMember, routeScopeEmpty} {
				status, body = f.get(t, key, path)
				assert.Equal(http.StatusNotFound, status, "%s: %s", key, body)
				assert.NotContains(body, "UNSEEN", key)
				assert.NotContains(body, sharedMarker, key)
			}
		})
	}
	for _, path := range f.recordReads(f.seenPerson, f.seenJob, f.seenMatch) {
		t.Run("visible "+path, func(t *testing.T) {
			assert := assert.New(t)
			status, body := f.get(t, routeScopeLimited, path)
			assert.Equal(http.StatusOK, status, body)
			assert.NotContains(body, "UNSEEN")
			assert.NotContains(body, sharedMarker)
			status, body = f.get(t, routeScopeEmpty, path)
			assert.Equal(http.StatusNotFound, status, body)
			assert.NotContains(body, "SEEN")
		})
	}
}

func TestHiddenPeopleRecordReadsLikeAMissingOne(t *testing.T) {
	f := newPeopleScopeFixture(t)
	for hidden, missing := range map[string]string{
		"people/" + itoa(f.unseenPerson.id):                        "people/98765",
		"organizations/" + itoa(f.unseenPerson.organization):       "organizations/98765",
		"employments/" + itoa(f.unseenJob):                         "employments/98765",
		"identity/match-candidates/" + itoa(f.unseenMatch):         "identity/match-candidates/98765",
		"person-relationships/" + itoa(f.hiddenLink):               "person-relationships/98765",
		"people/by-uid?uid=" + f.unseenPerson.uid:                  "people/by-uid?uid=urn:uuid:00000000-0000-4000-8000-000000000000",
		"people/messaging-routes?person_uid=" + f.unseenPerson.uid: "people/messaging-routes?person_uid=urn:uuid:00000000-0000-4000-8000-000000000000",
	} {
		hiddenStatus, hiddenBody := f.get(t, routeScopeLimited, "/api/v1/"+hidden)
		missingStatus, missingBody := f.get(t, routeScopeLimited, "/api/v1/"+missing)
		assert.Equal(t, missingStatus, hiddenStatus, hidden)
		assert.Equal(t, missingBody, hiddenBody, hidden)
	}
}

func TestPeopleListsCoverOnlyVisibleSources(t *testing.T) {
	f := newPeopleScopeFixture(t)
	for _, list := range []struct {
		method, path, body string
		marker             string
		// total is what an administrator counts and limited what the limited
		// user does, in the named field; an empty name skips the count.
		count          string
		total, limited float64
	}{
		{"GET", "/api/v1/people", "", "NAME", "", 0, 0},
		{"GET", "/api/v1/people/directory", "", "NAME", "", 0, 0},
		{"GET", "/api/v1/people/contact-candidates?query=NAME", "", "NAME", "", 0, 0},
		{"GET", "/api/v1/organizations", "", "ORG", "total", 3, 1},
		{"GET", "/api/v1/identity/match-candidates", "", "MATCH", "", 0, 0},
		{"GET", "/api/v1/days/" + scopeDay, "", "NOTE", "entry_total_count", 2, 1},
		{"GET", "/api/v1/days/" + scopeDay + "/entries", "", "NOTE", "", 0, 0},
	} {
		t.Run(list.path, func(t *testing.T) {
			assert := assert.New(t)
			count := func(body string) any {
				var fields map[string]any
				require.NoError(t, json.Unmarshal([]byte(body), &fields))
				return fields[list.count]
			}
			status, body := f.send(t, routeScopeAdmin, list.method, list.path, list.body)
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(body, "UNSEEN"+list.marker, "administrator")
			assert.Contains(strings.ReplaceAll(body, "UNSEEN", ""), "SEEN"+list.marker, "administrator")
			if list.count != "" {
				assert.InDelta(list.total, count(body), 0, "administrator count")
			}

			status, body = f.send(t, routeScopeLimited, list.method, list.path, list.body)
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(body, "SEEN"+list.marker, "limited user keeps their own data")
			assert.NotContains(body, "UNSEEN", "limited user")
			assert.NotContains(body, sharedMarker, "limited user")
			if list.count != "" {
				assert.InDelta(list.limited, count(body), 0, "limited count")
			}

			status, body = f.send(t, routeScopeEmpty, list.method, list.path, list.body)
			require.Equal(t, http.StatusOK, status, body)
			assert.NotContains(body, "SEEN", "user without a source")
			assert.NotContains(body, sharedMarker, "user without a source")
		})
	}
}

// rankedPeople answers a semantic search with every person.
type rankedPeople struct{ people []store.Person }

func (r rankedPeople) Search(context.Context, string, int, int64) ([]personsearch.Result, error) {
	results := make([]personsearch.Result, len(r.people))
	for i, person := range r.people {
		results[i] = personsearch.Result{Person: person, Score: 1}
	}
	return results, nil
}

func TestPeopleSearchesCoverOnlyVisibleSources(t *testing.T) {
	f := newPeopleScopeFixture(t)
	people, err := f.st.ListPersonsContext(t.Context())
	require.NoError(t, err)
	f.srv.personSearchEngine = rankedPeople{people}
	f.srv.vectorStatus = VectorStatusReady
	// It returns no observed person: TestParticipantQueriesMatchVisibleValuesOnly
	// covers those with a real cache, and this test the curated people.
	f.srv.SetAnalyticsEngine(&peopleAPIEngine{completionResult: &query.PeopleCompletionResponse{}}, "test")
	for path, body := range map[string]string{
		"/api/v1/people/search":            `{"query":"name"}`,
		"/api/v1/participants/completions": `{"query":"org"}`,
	} {
		assert := assert.New(t)
		status, answer := f.send(t, routeScopeAdmin, http.MethodPost, path, body)
		require.Equal(t, http.StatusOK, status, answer)
		assert.Contains(answer, "UNSEENNAME", "administrator: %s", path)
		assert.Contains(answer, sharedMarker+"NAME", "administrator: %s", path)
		status, answer = f.send(t, routeScopeLimited, http.MethodPost, path, body)
		require.Equal(t, http.StatusOK, status, answer)
		assert.Contains(answer, "SEENNAME", "limited user keeps their own data: %s", path)
		assert.NotContains(answer, "UNSEEN", path)
		assert.NotContains(answer, sharedMarker, path)
		status, answer = f.send(t, routeScopeEmpty, http.MethodPost, path, body)
		require.Equal(t, http.StatusOK, status, answer)
		assert.NotContains(answer, "SEEN", path)
		assert.NotContains(answer, sharedMarker, path)
	}
}

func TestPersonGraphOmitsHiddenPeople(t *testing.T) {
	assert := assert.New(t)
	f := newPeopleScopeFixture(t)
	// The seen person reaches the outsider only through the hidden person.
	outsider, _, err := f.st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(),
		func() int64 {
			id, err := f.st.EnsureParticipant("bridge@people.example.test", "BRIDGENAME", "people.example.test")
			require.NoError(t, err)
			require.NoError(t, f.st.ReplaceMessageRecipients(f.seen.message, "x-bridge", []int64{id}, []string{"BRIDGENAME"}))
			return id
		}(), new("BRIDGENAME"))
	require.NoError(t, err)
	_, err = f.st.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{
		SourcePersonID: f.unseenPerson.id, TargetPersonID: outsider.ID, TypeSlug: "friend", Source: store.ProvenanceUser, Actor: "user",
	})
	require.NoError(t, err)

	path := "/api/v1/people/" + itoa(f.seenPerson.id)
	_, body := f.get(t, routeScopeAdmin, path+"/network?depth=3")
	assert.Contains(body, "UNSEENNAME")
	assert.Contains(body, "BRIDGENAME")
	_, body = f.get(t, routeScopeLimited, path+"/network?depth=3")
	assert.Contains(body, "SEENORG")
	assert.NotContains(body, "UNSEEN")
	assert.NotContains(body, "BRIDGENAME", "the path to this person crosses a hidden one")

	_, body = f.get(t, routeScopeAdmin, path+"/relationships")
	assert.Contains(body, "UNSEENNAME")
	_, body = f.get(t, routeScopeLimited, path+"/relationships")
	assert.JSONEq(`{"relationships":[]}`, body)
}

func TestMembersCannotReachHiddenPeopleThroughWrites(t *testing.T) {
	f := newPeopleScopeFixture(t)
	hidden, own := itoa(f.unseenPerson.id), itoa(f.seenPerson.id)
	for _, write := range []struct{ method, path, body string }{
		{"PATCH", "/api/v1/people/" + hidden, `{"display_name":"Renamed"}`},
		{"POST", "/api/v1/people", `{"participant_id":` + itoa(f.unseenPerson.participant) + `}`},
		{"POST", "/api/v1/people", `{"participant_id":` + itoa(f.sharedPerson.participant) + `}`},
		{"POST", "/api/v1/people/" + own + "/merge", `{"absorbed_person_id":` + hidden + `}`},
		{"POST", "/api/v1/person-relationships", `{"source_person_id":` + own + `,"target_person_id":` + hidden + `,"relationship_type_slug":"friend"}`},
		{"POST", "/api/v1/employments", `{"person_id":` + hidden + `,"organization_id":` + itoa(f.seenPerson.organization) + `,"source":"user"}`},
		{"POST", "/api/v1/days/" + scopeDay + "/entries", `{"body":"note","person_ids":[` + hidden + `]}`},
		{"DELETE", "/api/v1/days/entries/" + itoa(f.hiddenNote), ``},
		{"POST", "/api/v1/identity/match-candidates/" + itoa(f.unseenMatch) + "/review/accept", `{}`},
	} {
		status, body := f.send(t, routeScopeMember, write.method, write.path, write.body)
		assert.Equal(t, http.StatusNotFound, status, "%s %s: %s", write.method, write.path, body)
		assert.NotContains(t, body, "UNSEEN")
	}
	status, body := f.send(t, routeScopeMember, "POST", "/api/v1/people", `{"participant_id":`+itoa(f.seenPerson.participant)+`}`)
	assert.Equal(t, http.StatusOK, status, body)
}

func TestMembersCannotNameHiddenRecordsInWrites(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)

	job, err := f.st.GetEmploymentContext(t.Context(), f.seenJob)
	require.NoError(err)
	patch := func(person, organization int64) (int, string) {
		response := performSessionRequest(t, f.srv, http.MethodPatch, "/api/v1/employments/"+itoa(f.seenJob),
			[]byte(`{"person_id":`+itoa(person)+`,"organization_id":`+itoa(organization)+`,"source":"user"}`),
			withKey(routeScopeMember, "If-Match", employmentETag(*job)), false)
		return response.Code, response.Body.String()
	}
	for _, target := range [][2]int64{
		{f.unseenPerson.id, f.seenPerson.organization}, {f.seenPerson.id, f.unseenPerson.organization},
	} {
		status, body := patch(target[0], target[1])
		assert.Equal(http.StatusNotFound, status, body)
	}
	status, body := patch(f.seenPerson.id, f.seenPerson.organization)
	assert.Equal(http.StatusOK, status, body)

	link := func(a, b int64) (int, string) {
		return f.send(t, routeScopeMember, http.MethodPost, "/api/v1/identity/links",
			`{"participant_a":`+itoa(a)+`,"participant_b":`+itoa(b)+`}`)
	}
	status, body = link(f.seenPerson.participant, f.unseenPerson.participant)
	assert.Equal(http.StatusNotFound, status, body)
	// The shared participant is visible, the shared person is not.
	status, body = link(f.seenPerson.participant, f.sharedPerson.participant)
	assert.Equal(http.StatusNotFound, status, body)
	assert.Contains(body, "participant_not_found")

	for path, base := range map[string]string{
		"/api/v1/people/" + itoa(f.seenPerson.id) + "/attributes/any":              `{`,
		"/api/v1/organizations/" + itoa(f.seenPerson.organization) + "/attributes": `{"definition_slug":"any","source":"user",`,
	} {
		method := http.MethodPut
		if strings.Contains(path, "organizations") {
			method = http.MethodPost
		}
		status, body = f.send(t, routeScopeMember, method, path,
			base+`"value":{"type":"record_reference","record_type":"person","record_id":`+itoa(f.unseenPerson.id)+`}}`)
		assert.Equal(http.StatusNotFound, status, "%s: %s", path, body)
		assert.Contains(body, "person_profile_not_found", path)
	}
}

func TestMembersCannotPromoteAClusterWithAHiddenIdentity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	mention := func(marker string, message int64) int64 {
		id, err := f.st.EnsureParticipant(strings.ToLower(marker)+"@cluster.example.test", marker+"NAME", "cluster.example.test")
		require.NoError(err)
		require.NoError(f.st.ReplaceMessageRecipients(message, "x-"+strings.ToLower(marker), []int64{id}, []string{marker + "NAME"}))
		return id
	}
	hidden, visible := mention("HIDDENALIAS", f.unseen.message), mention("OWNALIAS", f.seen.message)
	_, err := f.st.LinkParticipants(hidden, visible)
	require.NoError(err)
	before, err := f.st.ListPersonsContext(t.Context())
	require.NoError(err)

	body := `{"participant_id":` + itoa(visible) + `}`
	status, answer := f.send(t, routeScopeMember, http.MethodPost, "/api/v1/people", body)
	assert.Equal(http.StatusNotFound, status, answer)
	assert.NotContains(answer, "HIDDENALIAS")
	after, err := f.st.ListPersonsContext(t.Context())
	require.NoError(err)
	assert.Len(after, len(before), "the refusal leaves no profile")

	status, answer = f.send(t, routeScopeAdmin, http.MethodPost, "/api/v1/people", body)
	assert.Equal(http.StatusCreated, status, answer)
}

func TestRetiredOrganizationFollowsEveryMerge(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	ctx := t.Context()
	create := func(name string) *store.Organization {
		organization, err := f.st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: name, Kind: store.OrganizationKindCompany})
		require.NoError(err)
		return organization
	}
	first, second := create("FIRSTORG"), create("SECONDORG")
	merged, err := f.st.MergeOrganizationsContext(ctx, second.ID, second.Revision, first.ID, first.Revision)
	require.NoError(err)
	path := "/api/v1/organizations/" + itoa(first.ID)
	status, body := f.get(t, routeScopeLimited, path)
	assert.Equal(http.StatusOK, status, body)

	final, err := f.st.GetOrganizationContext(ctx, f.unseenPerson.organization)
	require.NoError(err)
	_, err = f.st.MergeOrganizationsContext(ctx, final.ID, final.Revision, merged.ID, merged.Revision)
	require.NoError(err)
	for _, id := range []int64{first.ID, second.ID, final.ID} {
		status, body = f.get(t, routeScopeLimited, "/api/v1/organizations/"+itoa(id))
		assert.Equal(http.StatusNotFound, status, body)
	}
	status, body = f.get(t, routeScopeAdmin, path)
	assert.Equal(http.StatusOK, status, body)
}

func TestPeopleReadsThatNameNoSourceNeedAnAdministrator(t *testing.T) {
	f := newPeopleScopeFixture(t)
	for _, path := range []string{
		"/carddav/status", "/carddav/books", "/carddav/conflicts", "/carddav/conflicts/1", "/carddav/runs",
		"/carddav/connections", "/carddav/publications/1", "/integrations/tasks/search?q=a",
		"/people/1/merges", "/person-merges/1", "/person-merges/1/snapshot",
	} {
		for _, key := range []string{routeScopeLimited, routeScopeMember, routeScopeEmpty} {
			status, body := f.get(t, key, "/api/v1"+path)
			assert.Equal(t, http.StatusForbidden, status, "%s %s: %s", key, path, body)
		}
		status, body := f.get(t, routeScopeAdmin, "/api/v1"+path)
		assert.NotEqual(t, http.StatusForbidden, status, "administrator %s: %s", path, body)
	}
}

func TestOperationHistoryCoversOnlyVisibleSources(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	for i, run := range []struct {
		source int64
		status string
	}{{f.unseen.id, "completed"}, {f.unseen.id, "completed"}, {f.seen.id, "failed"}} {
		at := time.Now().UTC().Add(time.Duration(i-10) * time.Minute)
		_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(
			`INSERT INTO sync_runs (source_id, sync_type, started_at, completed_at, status) VALUES (?, 'full', ?, ?, ?)`),
			run.source, at, at, run.status)
		require.NoError(err)
	}

	runs := func(key, query string) OperationRunsResponse {
		status, body := f.get(t, key, "/api/v1/operations/runs"+query)
		require.Equal(http.StatusOK, status, body)
		var response OperationRunsResponse
		require.NoError(json.Unmarshal([]byte(body), &response))
		return response
	}
	all := runs(routeScopeAdmin, "")
	own := runs(routeScopeLimited, "")
	assert.Len(all.Runs, 3)
	assert.Len(own.Runs, 1)
	assert.Empty(runs(routeScopeEmpty, "").Runs)
	assert.Empty(runs(routeScopeLimited, "?kind=person_sweep").Runs, "an archive-wide ledger names no source")

	visible := 0
	for _, run := range all.Runs {
		status, body := f.get(t, routeScopeLimited, "/api/v1/operations/runs/"+run.ID)
		switch status {
		case http.StatusOK:
			visible++
		default:
			assert.Equal(http.StatusNotFound, status, body)
		}
		status, _ = f.get(t, routeScopeAdmin, "/api/v1/operations/runs/"+run.ID)
		assert.Equal(http.StatusOK, status)
	}
	assert.Equal(1, visible)

	lanes := func(key string) OperationStatusResponse {
		status, body := f.get(t, key, "/api/v1/operations/status")
		require.Equal(http.StatusOK, status, body)
		var response OperationStatusResponse
		require.NoError(json.Unmarshal([]byte(body), &response))
		return response
	}
	assert.Greater(len(lanes(routeScopeAdmin).Lanes), 1)
	limited := lanes(routeScopeLimited).Lanes
	require.Len(limited, 1)
	assert.NotNil(limited[0].Latest)
	assert.Nil(limited[0].LatestSuccessful, "only the hidden source completed a run")
	empty := lanes(routeScopeEmpty).Lanes
	require.Len(empty, 1)
	assert.Nil(empty[0].Latest)
}

func TestVisualStatusKeepsArchiveCountersFromLimitedUsers(t *testing.T) {
	assert := assert.New(t)
	f := newRouteScopeFixture(t)
	var coverageScans int
	f.srv.visualStatus = func(_ context.Context, coverage bool) (visual.Status, error) {
		if coverage {
			coverageScans++
		}
		return visual.Status{
			Generation: store.VisualGeneration{ID: 3, Model: "synthetic-model", SourceFence: 4242},
			Eligible:   4242, Current: 4242, JournalHighWater: 4242, ReconciliationComplete: true,
			Formats: []visual.FormatCoverage{},
		}, nil
	}
	status, body := f.get(t, routeScopeLimited, "/api/v1/multimodal/status?coverage=1")
	assert.Equal(http.StatusOK, status, body)
	assert.Contains(body, "synthetic-model")
	assert.NotContains(body, "4242")
	assert.Zero(coverageScans)
	_, body = f.get(t, routeScopeAdmin, "/api/v1/multimodal/status?coverage=1")
	assert.Contains(body, `"eligible":4242`)
	assert.Equal(1, coverageScans)
}

func TestSettingsKeepSourceSelectionsFromLimitedUsers(t *testing.T) {
	f := newRouteScopeFixture(t)
	settings := func(key string) map[string]bool {
		status, body := f.get(t, key, "/api/v1/settings")
		require.Equal(t, http.StatusOK, status, body)
		var response SettingsResponse
		require.NoError(t, json.Unmarshal([]byte(body), &response))
		keys := map[string]bool{}
		for _, setting := range response.Settings {
			keys[setting.Key] = true
		}
		return keys
	}
	admin, limited := settings(routeScopeAdmin), settings(routeScopeLimited)
	for _, key := range sourceSelectionSettings {
		assert.True(t, admin[key], key)
		assert.False(t, limited[key], key)
	}
	assert.Len(t, limited, len(admin)-len(sourceSelectionSettings))
}

func TestSimilarSearchNeedsAVisibleSeed(t *testing.T) {
	assert := assert.New(t)
	f := newRouteScopeFixture(t)
	backend := &fakeVectorBackend{loadVec: []float32{1, 0}, active: &vector.Generation{ID: 1, State: vector.GenerationActive}}
	f.srv.backend = backend
	f.srv.vectorStatus = VectorStatusReady
	path := func(id int64) string { return "/api/v1/search/similar?message_id=" + itoa(id) }

	hiddenStatus, hiddenBody := f.get(t, routeScopeLimited, path(f.unseen.message))
	missingStatus, missingBody := f.get(t, routeScopeLimited, path(98765))
	assert.Equal(http.StatusNotFound, hiddenStatus, hiddenBody)
	assert.Equal(missingStatus, hiddenStatus)
	assert.Equal(missingBody, hiddenBody)
	status, body := f.get(t, routeScopeLimited, path(f.seen.message))
	assert.NotEqual(http.StatusNotFound, status, body)
	status, body = f.get(t, routeScopeAdmin, path(f.unseen.message))
	assert.NotEqual(http.StatusNotFound, status, body)
}

func TestCanceledVisibilityLookupDoesNotAnswerTheNextRequest(t *testing.T) {
	f := newRouteScopeFixture(t)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	request := httptest.NewRequestWithContext(canceled, http.MethodGet, "/api/v1/accounts", nil)
	request.Header = withKey(routeScopeLimited)
	f.srv.Router().ServeHTTP(httptest.NewRecorder(), request)

	status, body := f.get(t, routeScopeLimited, "/api/v1/accounts")
	assert.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, routeSeenAccount)
}

func TestDisabledUserRefusalStaysCached(t *testing.T) {
	f := newRouteScopeFixture(t)
	user, err := f.st.GetUserByEmail(t.Context(), "limited@users.example.test")
	require.NoError(t, err)
	require.NoError(t, f.st.SetUserDisabled(t.Context(), user.ID, true))
	for range 2 {
		status, _ := f.get(t, routeScopeLimited, "/api/v1/accounts")
		assert.Equal(t, http.StatusUnauthorized, status)
	}
	assert.Len(t, f.srv.visibility.entries, 1)
}

// personDetailEngine answers the person detail with the members it is asked for.
type personDetailEngine struct {
	peopleAPIEngine
}

func (*personDetailEngine) GetPerson(_ context.Context, id int64, _ query.Context, members []int64) (*query.PersonSummary, error) {
	return &query.PersonSummary{ID: id, ActivityCount: int64(len(members))}, nil
}

func TestParticipantDetailOmitsHiddenIdentities(t *testing.T) {
	assert := assert.New(t)
	f := newPeopleScopeFixture(t)
	f.srv.SetAnalyticsEngine(&personDetailEngine{}, "test")
	_, err := f.st.LinkParticipants(f.seenPerson.participant, func() int64 {
		id, err := f.st.EnsureParticipant("unseenalias@people.example.test", "UNSEENALIAS", "people.example.test")
		require.NoError(t, err)
		require.NoError(t, f.st.ReplaceMessageRecipients(f.unseen.message, "x-alias", []int64{id}, []string{"UNSEENALIAS"}))
		return id
	}())
	require.NoError(t, err)

	path := "/api/v1/participants/" + itoa(f.seenPerson.participant)
	status, body := f.get(t, routeScopeAdmin, path)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(body, "UNSEENALIAS")
	assert.Contains(body, `"profile"`)
	status, body = f.get(t, routeScopeLimited, path)
	require.Equal(t, http.StatusOK, status, body)
	assert.NotContains(body, "UNSEENALIAS")
	assert.NotContains(body, `"profile"`, "the profile also covers the hidden identity")
}

func TestMatchCandidatesHideAnIdentityHeldElsewhere(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	ctx := t.Context()
	own := f.mention(t, "SEENOWN", f.seen.message)
	linked := f.mention(t, "SEENLINKED", f.seen.message)
	elsewhere := f.mention(t, "ELSEWHERE", f.unseen.message)
	_, err := f.st.LinkParticipants(linked, elsewhere)
	require.NoError(err)
	candidate := func(left, right int64) int64 {
		value := itoa(left) + "-" + itoa(right)
		match, _, err := f.st.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
			LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right,
			Basis: store.IdentityMatchStableProviderID, NormalizedValue: &value,
			State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
		})
		require.NoError(err)
		_, err = f.st.DB().ExecContext(ctx, f.st.Rebind(
			`INSERT INTO identity_match_candidate_sources (candidate_id, source_id) VALUES (?, ?)`), match.ID, f.seen.id)
		require.NoError(err)
		return match.ID
	}
	const base = "/api/v1/identity/match-candidates"
	decide := func(key string, id int64, decision string) (int, string) {
		review, err := f.st.GetIdentityMatchReviewContext(ctx, id)
		require.NoError(err)
		return f.send(t, key, http.MethodPost, base+"/"+itoa(id)+"/review/"+decision, `{"review_token":"`+review.ReviewToken+`"}`)
	}
	before, err := f.st.GetPersonContext(ctx, f.sharedPerson.id)
	require.NoError(err)

	// One side is bound to a hidden person, the other is linked to a hidden identity.
	for _, id := range []int64{candidate(own, f.sharedPerson.participant), candidate(own, linked)} {
		status, body := f.get(t, routeScopeAdmin, base+"/"+itoa(id))
		assert.Equal(http.StatusOK, status, body)
		status, body = f.get(t, routeScopeLimited, base+"/"+itoa(id))
		assert.Equal(http.StatusNotFound, status, body)
		_, body = f.get(t, routeScopeLimited, base)
		assert.NotContains(body, `"id":`+itoa(id)+`,`)
		_, body = f.get(t, routeScopeAdmin, base)
		assert.Contains(body, `"id":`+itoa(id)+`,`)
		for _, decision := range []string{"accept", "reject"} {
			status, body = decide(routeScopeMember, id, decision)
			assert.Equal(http.StatusNotFound, status, "%s: %s", decision, body)
		}
		match, err := f.st.GetIdentityMatchCandidateContext(ctx, id)
		require.NoError(err)
		assert.Equal(store.IdentityMatchStateCandidate, match.State)
	}
	after, err := f.st.GetPersonContext(ctx, f.sharedPerson.id)
	require.NoError(err)
	assert.Equal(before, after)

	visible := candidate(own, f.seenPerson.participant)
	status, body := f.get(t, routeScopeLimited, base+"/"+itoa(visible))
	assert.Equal(http.StatusOK, status, body)
	status, body = decide(routeScopeMember, visible, "accept")
	assert.Equal(http.StatusOK, status, body)
}

func TestMembersLinkOnlyIdentitiesTheySeeAsAWhole(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	ctx := t.Context()
	own, alias := f.mention(t, "SEENOWN", f.seen.message), f.mention(t, "SEENALIAS", f.seen.message)
	_, err := f.st.LinkParticipants(f.sharedPerson.participant, alias)
	require.NoError(err)
	before, err := f.st.GetPersonContext(ctx, f.sharedPerson.id)
	require.NoError(err)
	send := func(key, action string, a, b int64) (int, string) {
		return f.send(t, key, http.MethodPost, "/api/v1/identity/"+action, `{"participant_a":`+itoa(a)+`,"participant_b":`+itoa(b)+`}`)
	}
	_, missing := send(routeScopeMember, "links", own, 987654)
	for action, pair := range map[string][2]int64{
		"links": {own, f.sharedPerson.participant}, "unlinks": {alias, f.sharedPerson.participant},
	} {
		for _, pair := range [][2]int64{pair, {pair[1], pair[0]}} {
			status, body := send(routeScopeMember, action, pair[0], pair[1])
			assert.Equal(http.StatusNotFound, status, "%s: %s", action, body)
			assert.Equal(missing, body)
		}
	}
	// The alias belongs to the hidden person through its link.
	status, body := send(routeScopeMember, "links", own, alias)
	assert.Equal(http.StatusNotFound, status, body)
	after, err := f.st.GetPersonContext(ctx, f.sharedPerson.id)
	require.NoError(err)
	assert.Equal(before, after)

	for key, pair := range map[string][2]int64{
		routeScopeMember: {own, f.seenPerson.participant},
		routeScopeAdmin:  {f.mention(t, "SEENOTHER", f.seen.message), f.sharedPerson.participant},
	} {
		for _, action := range []string{"links", "unlinks"} {
			status, body = send(key, action, pair[0], pair[1])
			assert.Equal(http.StatusOK, status, "%s %s: %s", key, action, body)
		}
	}
}

func TestPeopleReadsOmitHiddenOrganizations(t *testing.T) {
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	f.srv.SetAnalyticsEngine(&peopleAPIEngine{completionResult: &query.PeopleCompletionResponse{}}, "test")
	second, _, err := f.st.CreatePersonFromParticipantContext(t.Context(), f.mention(t, "SEENSECOND", f.seen.message))
	require.NoError(err)
	title := "UNSEENROLE"
	var jobs []int64
	for _, person := range []int64{f.seenPerson.id, second.ID} {
		job, err := f.st.AddEmploymentContext(t.Context(), store.EmploymentInput{
			PersonID: person, OrganizationID: f.unseenPerson.organization, Title: &title, Source: store.ProvenanceUser,
			IsCurrent: new(true), IsPrimary: new(person == second.ID),
		})
		require.NoError(err)
		jobs = append(jobs, job.ID)
	}
	people := "/api/v1/people/"
	for name, read := range map[string]struct{ method, path, body, found string }{
		"employments":    {http.MethodGet, people + itoa(f.seenPerson.id) + "/employments", "", "SEENTITLE"},
		"primary":        {http.MethodGet, people + itoa(second.ID) + "/employments", "", `"employments":[]`},
		"directory":      {http.MethodGet, people + "directory", "", "SEENORG"},
		"completions":    {http.MethodPost, "/api/v1/participants/completions", `{"query":"unseen"}`, "rows"},
		"directory name": {http.MethodGet, people + "directory?organization=unseenorg", "", `"people":[]`},
		"directory ID":   {http.MethodGet, people + "directory?organization_id=" + itoa(f.unseenPerson.organization), "", `"people":[]`},
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			status, body := f.send(t, routeScopeAdmin, read.method, read.path, read.body)
			assert.Equal(http.StatusOK, status, body)
			assert.Contains(body, "UNSEEN", "administrator")
			status, body = f.send(t, routeScopeLimited, read.method, read.path, read.body)
			assert.Equal(http.StatusOK, status, body)
			assert.Contains(body, read.found)
			assert.NotContains(body, "UNSEEN")
			assert.NotContains(body, `"organization_id":`+itoa(f.unseenPerson.organization)+`,`)
		})
	}
	status, body := f.get(t, routeScopeLimited, "/api/v1/employments/"+itoa(jobs[0]))
	assert.Equal(t, http.StatusNotFound, status, body)
	status, body = f.get(t, routeScopeLimited, people+"directory?organization=seenorg")
	assert.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "SEENNAME")
}

func TestReactionsTieAPersonToASource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	react := func(message, participant int64) {
		require.NoError(f.st.ReplaceReactionsAndMetadataContext(t.Context(), message,
			[]store.ReactionRef{{ParticipantID: participant, Type: "emoji", Value: "+", CreatedAt: time.Now()}}, sql.NullString{}))
	}
	only := f.mention(t, "SEENREACTION")
	created, _, err := f.st.CreatePersonFromParticipantContext(t.Context(), only)
	require.NoError(err)
	path := "/api/v1/people/" + itoa(created.ID)
	status, body := f.get(t, routeScopeLimited, path)
	assert.Equal(http.StatusNotFound, status, "no source mentions the person: %s", body)
	react(f.seen.message, only)
	status, body = f.get(t, routeScopeLimited, path)
	assert.Equal(http.StatusOK, status, body)
	react(f.unseen.message, only)
	status, body = f.get(t, routeScopeLimited, path)
	assert.Equal(http.StatusNotFound, status, "a hidden source mentions the person: %s", body)
	status, body = f.get(t, routeScopeAdmin, path)
	assert.Equal(http.StatusOK, status, body)
}

func TestPersonReadsOmitReferencesToHiddenPeople(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPeopleScopeFixture(t)
	target := string(store.AttributeObjectPerson)
	definition, err := f.st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{
		UniversalID: "scope:contact", ObjectType: store.AttributeObjectPerson, Slug: "scope_contact", Label: "Contact",
		ValueType: store.AttributeValueRecordReference, FieldType: store.AttributeFieldType(target), RecordTarget: &target,
		Cardinality: store.AttributeCardinalityMulti, Ownership: store.AttributeOwnershipUser, APIMutable: true, UIEditable: true,
	})
	require.NoError(err)
	for i, id := range []int64{f.seenPerson.id, f.unseenPerson.id} {
		_, err := f.st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
			PersonID: f.seenPerson.id, DefinitionSlug: definition.Slug, Ordinal: new(int64(i)), Source: store.ProvenanceUser,
			Value: store.AttributeValue{Type: store.AttributeValueRecordReference, RecordType: &target, RecordID: &id},
		})
		require.NoError(err)
	}
	path := "/api/v1/people/" + itoa(f.seenPerson.id) + "/attributes?history=true"
	hidden, visible := `"record_id":`+itoa(f.unseenPerson.id)+`}`, `"record_id":`+itoa(f.seenPerson.id)+`}`
	_, body := f.get(t, routeScopeAdmin, path)
	assert.Contains(body, hidden)
	_, body = f.get(t, routeScopeLimited, path)
	assert.Contains(body, visible)
	assert.NotContains(body, hidden)
}

func TestHiddenParticipantReadsLikeAMissingOne(t *testing.T) {
	f := newPeopleScopeFixture(t)
	// The analytics cache holds other people than the store, all in one source.
	f.srv.SetAnalyticsEngine(newRelationshipsDuckDBFixture(t, time.Now().UTC()), "test")
	for path, read := range map[string]struct{ method, body string }{
		"/participants/%": {http.MethodGet, ""}, "/participants/%/inboxes": {http.MethodGet, ""},
		"/participants/%/summary": {http.MethodPost, `{}`}, "/participants/%/timeline": {http.MethodPost, `{}`},
		"/participants/%/files/search": {http.MethodPost, `{"predicate":{}}`},
		"/relationships/%/timeline":    {http.MethodPost, `{}`}, "/relationships/%/calendar": {http.MethodPost, `{"year":2026,"timezone":"UTC"}`},
	} {
		send := func(key string, id int64) (int, string) {
			return f.send(t, key, read.method, "/api/v1"+strings.ReplaceAll(path, "%", itoa(id)), read.body)
		}
		wantStatus, wantBody := send(routeScopeEmpty, 987654321)
		require.NotEqual(t, http.StatusServiceUnavailable, wantStatus, wantBody)
		for _, id := range []int64{relAliceID, relAlice2ID, relNewsletterID} {
			status, body := send(routeScopeEmpty, id)
			assert.Equal(t, wantStatus, status, "%s: %s", path, body)
			// The timeline repeats the ID that it was asked for.
			assert.Equal(t, wantBody, strings.ReplaceAll(body, `"canonical_id":`+itoa(id)+`,`, `"canonical_id":987654321,`), path)
		}
		if !strings.HasSuffix(path, "/files/search") { // The cache holds no file.
			_, body := send(routeScopeAdmin, relAliceID)
			assert.NotEqual(t, wantBody, strings.ReplaceAll(body, `"canonical_id":`+itoa(relAliceID)+`,`, `"canonical_id":987654321,`), "administrator: %s", path)
		}
	}
}

// introducedStore answers a contact state that names an introducer.
type introducedStore struct {
	routeScopeStore

	introducer store.FirstContactIntroducer
}

func (s introducedStore) ContactStateContext(_ context.Context, person int64, _ time.Time) (store.ContactState, error) {
	introducer := s.introducer
	return store.ContactState{PersonID: person, FirstContactKind: store.FirstContactEmailIntro, Introducer: &introducer}, nil
}

func TestContactStateOmitsAHiddenIntroducer(t *testing.T) {
	assert := assert.New(t)
	f := newPeopleScopeFixture(t)
	base, ok := f.srv.store.(routeScopeStore)
	require.True(t, ok)
	path := "/api/v1/people/" + itoa(f.seenPerson.id) + "/contact-state"
	for marker, introducer := range map[string]store.FirstContactIntroducer{
		"SEEN": {ParticipantID: f.seenPerson.participant, PersonID: &f.seenPerson.id}, "SEENOWN": {ParticipantID: f.mention(t, "SEENOWN", f.seen.message)},
		"UNSEEN": {ParticipantID: f.unseenPerson.participant, PersonID: &f.unseenPerson.id}, sharedMarker: {ParticipantID: f.sharedPerson.participant, PersonID: &f.sharedPerson.id},
		"UNSEENOWN": {ParticipantID: f.mention(t, "UNSEENOWN", f.unseen.message)},
	} {
		introducer.DisplayName = marker
		f.srv.store = introducedStore{base, introducer}
		status, body := f.get(t, routeScopeAdmin, path)
		assert.Equal(http.StatusOK, status, body)
		assert.Contains(body, `"`+marker+`"`)
		status, body = f.get(t, routeScopeLimited, path)
		assert.Equal(http.StatusOK, status, body)
		assert.Equal(strings.HasPrefix(marker, "SEEN"), strings.Contains(body, `"introducer"`), marker)
	}
}

// scoredEngine answers with the values the cache computes over all sources.
type scoredEngine struct {
	peopleAPIEngine

	rows []int64
}

func (e *scoredEngine) summaries() []query.PersonSummary {
	rows := make([]query.PersonSummary, 0, len(e.rows))
	for _, id := range e.rows {
		rows = append(rows, query.PersonSummary{
			ID: id, CurrentRelationshipTemperature: 71, PeakRelationshipTemperature: 82, PeakRelationshipYear: 1993,
		})
	}
	return rows
}

func (e *scoredEngine) SearchPeople(context.Context, query.PersonSearchRequest) (*query.PersonSearchResponse, error) {
	return &query.PersonSearchResponse{Rows: e.summaries()}, nil
}

func (e *scoredEngine) GetPerson(context.Context, int64, query.Context, []int64) (*query.PersonSummary, error) {
	return &e.summaries()[0], nil
}

func (e *scoredEngine) GetPersonSummary(context.Context, int64, query.ExploreRequest, []int64) (*query.PersonSearchResponse, error) {
	return &query.PersonSearchResponse{Rows: e.summaries()[:1]}, nil
}

func (e *scoredEngine) Relationships(context.Context, query.RelationshipsRequest) (*query.RelationshipsResponse, error) {
	return &query.RelationshipsResponse{Rows: []query.RelationshipRow{{CanonicalID: e.rows[0], MemberIDs: slices.Clone(e.rows)}}}, nil
}

func (*scoredEngine) ResolveCanonicalParticipant(_ context.Context, id int64) (int64, error) {
	return id, nil
}

func (*scoredEngine) RelationshipCalendar(context.Context, query.RelationshipCalendarRequest) (*query.RelationshipCalendarResponse, error) {
	return &query.RelationshipCalendarResponse{}, nil
}

func (*scoredEngine) RelationshipTimeline(context.Context, query.RelationshipTimelineRequest) (*query.RelationshipTimelineResponse, error) {
	return &query.RelationshipTimelineResponse{}, nil
}

func TestArchiveWideActivityNeedsAWhollyVisibleIdentity(t *testing.T) {
	assert := assert.New(t)
	f := newPeopleScopeFixture(t)
	whole := f.mention(t, "SEENWHOLE", f.seen.message)
	shared := f.mention(t, "SEENSHARED", f.seen.message, f.unseen.message)
	elsewhere := f.mention(t, "ELSEWHERE", f.unseen.message)
	engine := &scoredEngine{}
	f.srv.SetAnalyticsEngine(engine, "test")
	const score = `"peak_relationship_year":1993`

	for id, want := range map[int64]int{whole: http.StatusOK, shared: http.StatusNotFound, elsewhere: http.StatusNotFound} {
		engine.rows = []int64{id}
		path := "/api/v1/relationships/" + itoa(id) + "/calendar"
		status, body := f.send(t, routeScopeLimited, http.MethodPost, path, `{"year":2026}`)
		assert.Equal(want, status, body)
		status, body = f.send(t, routeScopeAdmin, http.MethodPost, path, `{"year":2026}`)
		assert.Equal(http.StatusOK, status, body)
		for _, read := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/v1/participants/search", `{"predicate":{}}`},
			{http.MethodGet, "/api/v1/participants/" + itoa(id), ""},
			{http.MethodPost, "/api/v1/participants/" + itoa(id) + "/summary", `{}`},
		} {
			status, body = f.send(t, routeScopeAdmin, read.method, read.path, read.body)
			assert.Equal(http.StatusOK, status, body)
			assert.Contains(body, score, read.path)
			status, body = f.send(t, routeScopeLimited, read.method, read.path, read.body)
			wantRead := http.StatusOK
			if id == elsewhere && strings.Contains(read.path, itoa(id)) {
				wantRead = http.StatusNotFound
			}
			assert.Equal(wantRead, status, body)
			assert.Equal(want == http.StatusOK, strings.Contains(body, score), "%s: %s", read.path, body)
		}
	}

	engine.rows = []int64{whole, elsewhere}
	for key, members := range map[string]string{
		routeScopeAdmin: `"member_ids":[` + itoa(whole) + `,` + itoa(elsewhere) + `]`, routeScopeLimited: `"member_ids":[` + itoa(whole) + `]`,
	} {
		status, body := f.send(t, key, http.MethodPost, "/api/v1/relationships", `{}`)
		assert.Equal(http.StatusOK, status, body)
		assert.Contains(body, members)
	}
}
