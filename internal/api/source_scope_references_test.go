package api

import (
	"context"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/personsearch"
	"go.kenn.io/msgvault/internal/vector/visual"
)

// recordReference matches a query parameter or a body field that names a
// person, an organization, a participant, a conversation or a merge.
var recordReference = regexp.MustCompile(`(^|_)(person|organization|participant|conversation|merge|record)_(ids?|uid)$|^participant_[ab]$`)

// answerStamp matches the values that change with the time or the request.
var answerStamp = regexp.MustCompile(`"(cache_revision|checked_at)":"[^"]*"`)

// referenceRequest builds a request that names one record.
type referenceRequest struct {
	method, path, body string
	// kind is the record the reference names.
	kind string
	// revision is the If-Match tag; it can hold the reference.
	revision string
	// want is a part of the missing answer. It shows that the request got to
	// the reference.
	want string
}

// referenceRequests covers each reference to a record that a user who is not
// an administrator can send. % is the reference. An operation that takes a new
// reference needs an entry: TestEveryRecordRouteChecksVisibility asks for it.
func (f peopleScopeFixture) referenceRequests() map[string]referenceRequest {
	const (
		person, organization, participant = "person", "organization", "participant"
		conversation, uid                 = "conversation", "uid"
	)
	own := f.seenPerson
	missing := map[string]string{
		person: "person_profile_not_found", organization: "organization_not_found", participant: "participant_not_found",
	}
	get := func(kind, path, want string) referenceRequest {
		return referenceRequest{method: http.MethodGet, path: path, kind: kind, want: want}
	}
	post := func(kind, path, body string) referenceRequest {
		return referenceRequest{method: http.MethodPost, path: path, body: body, kind: kind, want: missing[kind]}
	}
	with := func(request referenceRequest, method, revision string) referenceRequest {
		request.method, request.revision = method, revision
		return request
	}
	wants := func(request referenceRequest, want string) referenceRequest {
		request.want = want
		return request
	}
	const target = `"value":{"type":"record_reference","record_type":"person","record_id":%}}`
	job, jobRevision := pathsOf("employments", f.seenJob, "")[0], `"employment-`+itoa(f.seenJob)+`-r1"`
	personRevision, organizationRevision := `"person-`+itoa(own.id)+`-r`+itoa(f.ownRevision)+`"`, `"organization-`+itoa(own.organization)+`-r1"`
	requests := map[string]referenceRequest{
		"createDayEntry person_ids":        post(person, "/api/v1/days/"+scopeDay+"/entries", `{"body":"note","person_ids":[%]}`),
		"createEmployment person_id":       post(person, "/api/v1/employments", `{"person_id":%,"organization_id":`+itoa(own.organization)+`,"source":"user"}`),
		"createEmployment organization_id": post(organization, "/api/v1/employments", `{"person_id":`+itoa(own.id)+`,"organization_id":%,"source":"user"}`),
		"patchEmployment person_id": with(post(person, job,
			`{"person_id":%,"organization_id":`+itoa(own.organization)+`,"source":"user"}`), http.MethodPatch, jobRevision),
		"patchEmployment organization_id": with(post(organization, job,
			`{"person_id":`+itoa(own.id)+`,"organization_id":%,"source":"user"}`), http.MethodPatch, jobRevision),

		"linkIdentityParticipants participant_a":   post(participant, "/api/v1/identity/links", `{"participant_a":%,"participant_b":`+itoa(own.participant)+`}`),
		"linkIdentityParticipants participant_b":   post(participant, "/api/v1/identity/links", `{"participant_a":`+itoa(own.participant)+`,"participant_b":%}`),
		"unlinkIdentityParticipants participant_a": post(participant, "/api/v1/identity/unlinks", `{"participant_a":%,"participant_b":`+itoa(own.participant)+`}`),
		"unlinkIdentityParticipants participant_b": post(participant, "/api/v1/identity/unlinks", `{"participant_a":`+itoa(own.participant)+`,"participant_b":%}`),

		"setPersonAttribute record_id": with(post(person, pathsOf("people", own.id, "/attributes/any")[0], `{`+target), http.MethodPut, ""),
		"setOrganizationAttribute record_id": post(person, pathsOf("organizations", own.organization, "/attributes")[0],
			`{"definition_slug":"any","source":"user",`+target),

		"mergeOrganization losing_organization_id": with(post(organization, pathsOf("organizations", own.organization, "/merge")[0],
			`{"losing_organization_id":%,"losing_revision":1}`), http.MethodPost, organizationRevision),
		"createPerson participant_id": post(participant, "/api/v1/people", `{"participant_id":%}`),
		"mergePersons absorbed_person_id": with(post(person, pathsOf("people", own.id, "/merge")[0],
			`{"absorbed_person_id":%}`), http.MethodPost, personRevision+`, "person-%-r1"`),
		"splitPersonMerge participant_ids": wants(with(post(participant, pathsOf("people", own.id, "/split")[0],
			`{"merge_id":`+itoa(f.ownMerge)+`,"participant_ids":[%]}`), http.MethodPost, personRevision), "person_split_invalid_participants"),
		"splitPersonMerge merge_id": wants(with(post("merge", pathsOf("people", own.id, "/split")[0],
			`{"merge_id":%,"participant_ids":[`+itoa(own.participant)+`]}`), http.MethodPost, personRevision), "person_merge_not_found"),
		"decidePersonMergeCandidate person_id": with(post(person, "/api/v1/person-merge-candidates/1/decision",
			`{"person_id":%,"decision":"accept"}`), http.MethodPost, `"person-%-r1"`),
		"createPersonRelationship source_person_id": post(person, "/api/v1/person-relationships",
			`{"source_person_id":%,"target_person_id":`+itoa(own.id)+`,"relationship_type_slug":"friend"}`),
		"createPersonRelationship target_person_id": post(person, "/api/v1/person-relationships",
			`{"source_person_id":`+itoa(own.id)+`,"target_person_id":%,"relationship_type_slug":"friend"}`),

		"listPersonRelationshipReviews person_id": get(person, "/api/v1/person-relationship-reviews?person_id=%", `[]`),
		"listDirectoryPeople organization_id":     get(organization, "/api/v1/people/directory?organization_id=%", `"people":[]`),
		"searchPeople organization_id":            wants(post(organization, "/api/v1/people/search", `{"query":"name","organization_id":%}`), `[]`),
		"getPersonMessagingRoutes person_uid":     get(uid, "/api/v1/people/messaging-routes?person_uid=%", "not_found"),
		"getPersonMessagingRoutes after_conversation_id": get(conversation,
			"/api/v1/people/messaging-routes?person_uid="+own.uid+"&after_conversation_id=%", "routes"),

		"searchMedia person_id":      get(person, "/api/v1/media/search?q=x&person_id=%", missing[person]),
		"searchMedia participant_id": get(participant, "/api/v1/media/search?q=x&participant_id=%", "media_search_unavailable"),
	}
	for _, field := range []string{"person_id", "sender_person_id", "participant_id"} {
		kind := person
		if field == "participant_id" {
			kind, missing[participant] = participant, "visual_search"
		}
		requests["searchVisualAttachments "+field] = post(kind, "/api/v1/search/attachments/visual",
			`{"text":"x","source_id":`+itoa(f.seen.id)+`,"`+field+`":%}`)
	}
	for operation, path := range map[string]string{"listMeetingActionItems": "actions", "getMeetingMetrics": "metrics"} {
		path = "/api/v1/meetings/" + path
		requests[operation+" person_id"] = post(person, path, `{"scope":{"person_id":%}}`)
		requests[operation+" participant_id"] = wants(post(participant, path, `{"scope":{"participant_id":%}}`), `{`)
		requests[operation+" participant_ids"] = wants(post(participant, path, `{"scope":{"participant_ids":[%]}}`), `{`)
	}
	for operation, path := range map[string]string{
		"getSubAggregates": "/aggregates/sub?view_type=domains&", "filterMessages": "/messages/filter?",
		"getGmailIDsByFilter": "/messages/gmail-ids?", "searchMessages": "/search?q=x&", "deepSearch": "/search/deep?q=x&",
		"fastSearch": "/search/fast?q=x&", "getTotalStats": "/stats/total?",
	} {
		requests[operation+" conversation_id"] = get(conversation, "/api/v1"+path+"conversation_id=%", `{`)
	}
	requests["listTextConversations participant_id"] = get(participant, "/api/v1/text/conversations?participant_id=%", `{`)
	requests["listTextConversationMessages participant_id"] = get(participant,
		"/api/v1/text/conversations/"+itoa(f.conversation(f.seen.message))+"/messages?participant_id=%", `{`)
	return requests
}

func (f peopleScopeFixture) conversation(message int64) int64 {
	var id int64
	if err := f.st.DB().QueryRow(f.st.Rebind(`SELECT conversation_id FROM messages WHERE id = ?`), message).Scan(&id); err != nil { //nolint:noctx // Test lookup.
		panic(err)
	}
	return id
}

// mention adds a participant that the given messages name.
func (f peopleScopeFixture) mention(t *testing.T, marker string, messages ...int64) int64 {
	t.Helper()
	id, err := f.st.EnsureParticipant(strings.ToLower(marker)+"@mention.example.test", marker+"NAME", "mention.example.test")
	require.NoError(t, err)
	for _, message := range messages {
		require.NoError(t, f.st.ReplaceMessageRecipients(message, "x-"+strings.ToLower(marker), []int64{id}, []string{marker + "NAME"}))
	}
	return id
}

// references returns the hidden values of a kind, and one that does not exist.
func (f peopleScopeFixture) references(kind string) (hidden []string, missing string) {
	const absent = 987654321
	missing = strconv.Itoa(absent)
	for _, person := range []peopleScopePerson{f.unseenPerson, f.sharedPerson} {
		switch kind {
		case "person":
			hidden = append(hidden, itoa(person.id))
		case "organization":
			hidden = append(hidden, itoa(person.organization))
		case "uid":
			hidden, missing = append(hidden, person.uid), "00000000-0000-4000-8000-000000000000"
		}
	}
	switch kind {
	case "participant":
		// The caller sees the messages of the shared participant itself.
		hidden = []string{itoa(f.unseenPerson.participant)}
	case "conversation":
		hidden = []string{itoa(f.conversation(f.unseen.message))}
	case "merge":
		hidden = []string{itoa(f.otherMerge), itoa(f.splitMerge)}
	}
	return hidden, missing
}

// mergeTwin merges a second person into the given one, so that a split can name
// the merge. The messages name the second person.
func (f peopleScopeFixture) mergeTwin(t *testing.T, marker string, survivor, message int64) (mergeID, revision int64) {
	t.Helper()
	require := require.New(t)
	ctx := t.Context()
	absorbed, _, err := f.st.CreatePersonFromParticipantContext(ctx, f.mention(t, marker, message))
	require.NoError(err)
	own, err := f.st.GetPersonContext(ctx, survivor)
	require.NoError(err)
	merged, err := f.st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: own.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: own.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: marker, Actor: "user",
	})
	require.NoError(err)
	return merged.Merge.ID, merged.Person.Revision
}

// organizationPeople keeps the people of an organization, as the engine does.
type organizationPeople struct {
	rankedPeople

	st *store.Store
}

func (o organizationPeople) Search(ctx context.Context, text string, limit int, organization int64) ([]personsearch.Result, error) {
	members, err := o.st.CurrentOrganizationMemberIDsContext(ctx, organization)
	if err != nil {
		return nil, err
	}
	results, err := o.rankedPeople.Search(ctx, text, limit, organization)
	return slices.DeleteFunc(results, func(result personsearch.Result) bool {
		return !slices.Contains(members, result.Person.ID)
	}), err
}

func TestHiddenAndMissingReferencesGetTheSameAnswer(t *testing.T) {
	f := newPeopleScopeFixture(t)
	f.srv.SetAnalyticsEngine(query.NewEngine(f.st.DB(), f.st.IsPostgreSQL()), "test")
	f.srv.mediaSearchRateLimiter.Close()
	f.srv.mediaSearchRateLimiter = NewRateLimiter(1000, 1000)
	f.srv.visualSearch = &visual.SearchService{}
	f.srv.visualSearch.SetScopeCheck(func(context.Context) error { return visual.ErrSearchNotReady })
	people, err := f.st.ListPersonsContext(t.Context())
	require.NoError(t, err)
	f.srv.personSearchEngine, f.srv.vectorStatus = organizationPeople{rankedPeople{people}, f.st}, VectorStatusReady
	f.ownMerge, f.ownRevision = f.mergeTwin(t, "SEENTWIN", f.seenPerson.id, f.seen.message)
	f.otherMerge, _ = f.mergeTwin(t, "UNSEENTWIN", f.unseenPerson.id, f.unseen.message)
	var revision int64
	f.splitMerge, revision = f.mergeTwin(t, "SHAREDTWIN", f.sharedPerson.id, f.unseen.message)
	_, err = f.st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: f.sharedPerson.id, MergeID: f.splitMerge, ExpectedSourceRevision: revision,
		ParticipantIDs: []int64{f.mention(t, "SHAREDTWIN")}, IdempotencyKey: "split", Actor: "user",
	})
	require.NoError(t, err)

	for name, request := range f.referenceRequests() {
		t.Run(name, func(t *testing.T) {
			hidden, missing := f.references(request.kind)
			answer := func(reference string) (int, string) {
				body := strings.ReplaceAll(request.body, "%", reference)
				headers := withKey(routeScopeMember, "Idempotency-Key", "reference")
				if request.revision != "" {
					headers.Set("If-Match", strings.ReplaceAll(request.revision, "%", reference))
				}
				response := performSessionRequest(t, f.srv, request.method, strings.ReplaceAll(request.path, "%", reference),
					[]byte(body), headers, false)
				return response.Code, answerStamp.ReplaceAllString(response.Body.String(), "")
			}
			wantStatus, wantBody := answer(missing)
			assert.Contains(t, wantBody, request.want)
			for _, reference := range hidden {
				status, body := answer(reference)
				assert.Equal(t, wantStatus, status, body)
				assert.Equal(t, wantBody, body)
			}
		})
	}
}

// requestReferences lists the query parameters and body fields of an operation
// that name a record.
func requestReferences(document *huma.OpenAPI, operation *huma.Operation) []string {
	found := map[string]bool{}
	add := func(name string) {
		if recordReference.MatchString(name) {
			found[name] = true
		}
	}
	visited := map[*huma.Schema]bool{}
	var walk func(schema *huma.Schema)
	walk = func(schema *huma.Schema) {
		if schema != nil && schema.Ref != "" {
			schema = document.Components.Schemas.SchemaFromRef(schema.Ref)
		}
		if schema == nil || visited[schema] {
			return
		}
		visited[schema] = true
		for name, property := range schema.Properties {
			add(name)
			walk(property)
		}
		walk(schema.Items)
		if additional, ok := schema.AdditionalProperties.(*huma.Schema); ok {
			walk(additional)
		}
		for _, schemas := range [][]*huma.Schema{schema.OneOf, schema.AnyOf, schema.AllOf} {
			for _, option := range schemas {
				walk(option)
			}
		}
	}
	for _, parameter := range operation.Parameters {
		if parameter.In == "query" {
			add(parameter.Name)
		}
	}
	if operation.RequestBody != nil {
		for _, content := range operation.RequestBody.Content {
			walk(content.Schema)
		}
	}
	return slices.Sorted(maps.Keys(found))
}

// TestEveryRecordRouteChecksVisibility fails when an operation open to limited
// users takes a record without a rule: in its path without an entry in
// scopedRecordOperations, or in its query or body without an entry in
// referenceRequests, which compares the answers for a hidden and a missing one.
func TestEveryRecordRouteChecksVisibility(t *testing.T) {
	assert := assert.New(t)
	prefixes := []string{
		"/api/v1/people/{id}", "/api/v1/organizations/{id}", "/api/v1/employments/{id}",
		"/api/v1/person-relationships/{id}", "/api/v1/identity/match-candidates/{id}", "/api/v1/days/entries/{id}",
		"/api/v1/relationships/{id}/calendar",
	}
	requests := newPeopleScopeFixture(t).referenceRequests()
	document := OpenAPIDocument()
	covered := map[string]bool{}
	for path, item := range document.Paths {
		byID := slices.ContainsFunc(prefixes, func(prefix string) bool {
			return path == prefix || strings.HasPrefix(path, prefix+"/")
		})
		for _, operation := range pathOperations(item) {
			if operation == nil || operationMinimumRole[operation.OperationID] == authz.RoleAdmin {
				continue
			}
			if byID {
				_, ok := scopedRecordOperations[operation.OperationID]
				assert.True(ok, "%s %s has no record visibility rule", operation.OperationID, path)
				covered[operation.OperationID] = true
			}
			for _, field := range requestReferences(document, operation) {
				name := operation.OperationID + " " + field
				_, ok := requests[name]
				assert.True(ok, "%s: no test compares a hidden and a missing record", name)
				covered[name] = true
			}
		}
	}
	for operation := range scopedRecordOperations {
		assert.True(covered[operation], "%s is not a record route open to limited users", operation)
	}
	for name := range requests {
		assert.True(covered[name], "%s is not a reference of an operation open to limited users", name)
	}
}

// TestMergeRetryAnswersFromTheRecord repeats a merge after it removed the
// absorbed person.
func TestMergeRetryAnswersFromTheRecord(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	f := newPeopleScopeFixture(t)
	absorbed, _, err := f.st.CreatePersonFromParticipantContext(t.Context(), f.mention(t, "SEENTWIN", f.seen.message))
	require.NoError(err)
	own, err := f.st.GetPersonContext(t.Context(), f.seenPerson.id)
	require.NoError(err)
	merge := func(id int64, key string) (int, string) {
		headers := withKey(routeScopeMember, "Idempotency-Key", key, "If-Match",
			`"person-`+itoa(own.ID)+`-r`+itoa(own.Revision)+`", "person-`+itoa(id)+`-r`+itoa(absorbed.Revision)+`"`)
		response := performSessionRequest(t, f.srv, http.MethodPost, "/api/v1/people/"+itoa(own.ID)+"/merge",
			[]byte(`{"absorbed_person_id":`+itoa(id)+`}`), headers, false)
		return response.Code, response.Body.String()
	}
	status, first := merge(absorbed.ID, "retry")
	require.Equal(http.StatusOK, status, first)
	status, again := merge(absorbed.ID, "retry")
	require.Equal(http.StatusOK, status, again)
	assert.Contains(again, `"display_name":"SEENNAME"`)
	_, missing := merge(987654321, "retry")
	for _, other := range []struct {
		id  int64
		key string
	}{{absorbed.ID, "new"}, {f.unseenPerson.id, "retry"}, {f.unseenPerson.id, "new"}} {
		status, body := merge(other.id, other.key)
		assert.Equal(http.StatusNotFound, status, body)
		assert.Equal(missing, body)
	}
}

func TestPersonDaysCountVisibleNotesOnly(t *testing.T) {
	f := newPeopleScopeFixture(t)
	_, err := f.st.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
		LocalDate: "2026-05-05", Body: "Synthetic", Author: "user", PersonIDs: []int64{f.seenPerson.id, f.unseenPerson.id},
	})
	require.NoError(t, err)
	path := "/api/v1/people/" + itoa(f.seenPerson.id) + "/days"
	_, body := f.get(t, routeScopeAdmin, path)
	assert.Contains(t, body, "2026-05-05")
	_, body = f.get(t, routeScopeLimited, path)
	assert.Contains(t, body, scopeDay)
	assert.NotContains(t, body, "2026-05-05")
	assert.Contains(t, body, `"total_count":1`)
}
