package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

// RecordVisibilityStore answers which records the request's source scope
// admits. A store without it cannot serve these records to a limited user.
type RecordVisibilityStore interface {
	VisibleRecordsContext(ctx context.Context, record store.ScopedRecord, ids []int64) (map[int64]bool, error)
}

// Node kinds of a person network.
const (
	networkNodePerson       = "person"
	networkNodeOrganization = "organization"
)

var errRecordVisibilityUnavailable = errors.New("record visibility is unavailable")

// scopedRecordOperations names the record each by-ID operation addresses with
// its {id}. The authorization middleware answers for a record outside the
// caller's sources as for a missing one, before the handler reads anything.
var scopedRecordOperations = map[string]store.ScopedRecord{
	"getPersonProfile":                   store.ScopedPerson,
	"patchPerson":                        store.ScopedPerson,
	"deletePerson":                       store.ScopedPerson,
	"listPersonAttributes":               store.ScopedPerson,
	"setPersonAttribute":                 store.ScopedPerson,
	"clearPersonAttribute":               store.ScopedPerson,
	"getPersonContactState":              store.ScopedPerson,
	"listPersonActivityDays":             store.ScopedPerson,
	"getPersonActivityDay":               store.ScopedPerson,
	"listPersonEmployments":              store.ScopedPerson,
	"listPersonFactClaims":               store.ScopedPerson,
	"listPersonFactDecisions":            store.ScopedPerson,
	"listPersonFactEvidence":             store.ScopedPerson,
	"listPersonFactEvidenceStatusEvents": store.ScopedPerson,
	"listPersonFactPins":                 store.ScopedPerson,
	"setPersonFactPin":                   store.ScopedPerson,
	"listPersonIdentities":               store.ScopedPerson,
	"mergePersons":                       store.ScopedPerson,
	"splitPersonMerge":                   store.ScopedPerson,
	"getPersonNetwork":                   store.ScopedPerson,
	"appendPersonNote":                   store.ScopedPerson,
	"getPersonStructuredProfile":         store.ScopedPerson,
	"patchPersonStructuredProfile":       store.ScopedPerson,
	"getPersonProfileHistory":            store.ScopedPerson,
	"getPersonProfileMediaContent":       store.ScopedPerson,
	"listPersonRelationships":            store.ScopedPerson,
	"getPersonTracking":                  store.ScopedPerson,
	"setPersonTracking":                  store.ScopedPerson,
	"explainPersonTier":                  store.ScopedPerson,
	"searchPersonFiles":                  store.ScopedPerson,
	"suggestPersonFiles":                 store.ScopedPerson,

	"getEmployment":        store.ScopedEmployment,
	"patchEmployment":      store.ScopedEmployment,
	"deleteEmployment":     store.ScopedEmployment,
	"endEmployment":        store.ScopedEmployment,
	"setPrimaryEmployment": store.ScopedEmployment,

	"getPersonRelationship":    store.ScopedPersonRelationship,
	"patchPersonRelationship":  store.ScopedPersonRelationship,
	"deletePersonRelationship": store.ScopedPersonRelationship,

	"getOrganization":                    store.ScopedOrganization,
	"patchOrganization":                  store.ScopedOrganization,
	"deleteOrganization":                 store.ScopedOrganization,
	"listOrganizationAttributes":         store.ScopedOrganization,
	"setOrganizationAttribute":           store.ScopedOrganization,
	"clearOrganizationAttribute":         store.ScopedOrganization,
	"listOrganizationEmployments":        store.ScopedOrganization,
	"getOrganizationHistory":             store.ScopedOrganization,
	"mergeOrganization":                  store.ScopedOrganization,
	"putOrganizationProfile":             store.ScopedOrganization,
	"getOrganizationProfileMediaContent": store.ScopedOrganization,

	"getIdentityMatchCandidate":          store.ScopedMatchCandidate,
	"reviewAcceptIdentityMatchCandidate": store.ScopedMatchCandidate,
	"reviewRejectIdentityMatchCandidate": store.ScopedMatchCandidate,

	// The activity calendar adds up every message of the whole identity.
	"getRelationshipCalendar": store.ScopedIdentity,

	"deleteDayEntry": store.ScopedDailyNoteEntry,
}

// missingRecordError is the answer each record's own handler gives for an ID
// that does not exist.
func missingRecordError(record store.ScopedRecord) *apiHTTPError {
	code, message := "not_found", "resource not found"
	switch record {
	case store.ScopedPerson:
		code, message = "person_profile_not_found", "Person profile not found"
	case store.ScopedEmployment:
		code, message = "employment_not_found", "Employment not found"
	case store.ScopedPersonRelationship:
		code, message = "person_relationship_not_found", "Person relationship not found"
	case store.ScopedOrganization:
		code, message = "organization_not_found", "Organization not found"
	case store.ScopedMatchCandidate:
		code, message = "identity_match_not_found", "Identity match candidate not found"
	case store.ScopedParticipant, store.ScopedIdentity:
		code, message = "participant_not_found", "Participant not found"
	case store.ScopedDailyNoteEntry:
	}
	return newAPIHTTPError(http.StatusNotFound, code, message)
}

// visibleRecords returns the predicate that keeps the records the request may
// see. It keeps every record for an unrestricted request.
func (s *Server) visibleRecords(ctx context.Context, record store.ScopedRecord, ids []int64) (func(int64) bool, error) {
	if !principalFromContext(ctx).Scoped() {
		return func(int64) bool { return true }, nil
	}
	if len(ids) == 0 {
		return func(int64) bool { return false }, nil
	}
	reader, ok := s.store.(RecordVisibilityStore)
	if !ok {
		return nil, errRecordVisibilityUnavailable
	}
	visible, err := reader.VisibleRecordsContext(scopedStoreReadContext(ctx), record, ids)
	if err != nil {
		return nil, err
	}
	return func(id int64) bool { return visible[id] }, nil
}

// recordAccessError refuses IDs outside the caller's sources, or returns nil.
func (s *Server) recordAccessError(ctx context.Context, record store.ScopedRecord, ids ...int64) *apiHTTPError {
	sees, err := s.visibleRecords(ctx, record, ids)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Error("record visibility lookup failed", "record", string(record), "error", err)
		}
		return newAPIHTTPError(http.StatusServiceUnavailable, "scope_unavailable", "Record visibility could not be checked")
	}
	for _, id := range ids {
		if !sees(id) {
			return missingRecordError(record)
		}
	}
	return nil
}

func (s *Server) requireVisibleRecords(w http.ResponseWriter, r *http.Request, record store.ScopedRecord, ids ...int64) bool {
	if refused := s.recordAccessError(r.Context(), record, ids...); refused != nil {
		writeAPIHTTPError(w, refused)
		return false
	}
	return true
}

// requireVisibleAttributeTarget refuses an attribute value that refers to a
// person outside the caller's sources. The store accepts no other reference.
func (s *Server) requireVisibleAttributeTarget(w http.ResponseWriter, r *http.Request, value store.AttributeValue) bool {
	if value.RecordType == nil || value.RecordID == nil || *value.RecordType != string(store.AttributeObjectPerson) {
		return true
	}
	return s.requireVisibleRecords(w, r, store.ScopedPerson, *value.RecordID)
}

// requireVisibleReference refuses a read limited to a person outside the
// caller's sources. A participant never fails here: a missing one gives an empty
// answer, and resolveReference reads a hidden one the same way.
func (s *Server) requireVisibleReference(ctx context.Context, w http.ResponseWriter, reference resolver.Reference) bool {
	if reference.Kind != resolver.ReferencePerson || reference.ID <= 0 {
		return true
	}
	if refused := s.recordAccessError(ctx, store.ScopedPerson, reference.ID); refused != nil {
		writeAPIHTTPError(w, refused)
		return false
	}
	return true
}

// unlinkedParticipants resolves a participant reference to that participant
// alone.
type unlinkedParticipants struct{}

// resolveReference resolves the participants of a person reference. One outside
// the caller's sources is linked to nothing, like a missing one, so a read
// limited to it finds none of the messages of its linked participants.
func (s *Server) resolveReference(
	ctx context.Context, profiles any, reference resolver.Reference, directions []personscope.Direction,
) (resolver.Resolution, error) {
	if reference.Kind == resolver.ReferenceParticipant && reference.ID > 0 {
		sees, err := s.visibleRecords(ctx, store.ScopedParticipant, []int64{reference.ID})
		if err != nil {
			return resolver.Resolution{}, err
		}
		if !sees(reference.ID) {
			profiles = unlinkedParticipants{}
		}
	}
	return resolver.Resolve(ctx, profiles, reference, directions)
}

// keepVisibleAttributes drops the values that refer to a person outside the
// caller's sources.
func keepVisibleAttributes[T any](ctx context.Context, s *Server, rows []T, value func(T) store.AttributeValue) ([]T, error) {
	return keepVisible(ctx, s, store.ScopedPerson, rows, func(row T) []int64 {
		if target := value(row); target.RecordID != nil {
			return []int64{*target.RecordID}
		}
		return nil
	})
}

// limitActivityScores clears the scores of the identities that the caller sees
// in part. The cache computes a score over all messages of an identity.
func (s *Server) limitActivityScores(ctx context.Context, people []query.PersonSummary) error {
	ids := make([]int64, 0, len(people))
	for _, person := range people {
		ids = append(ids, person.ID)
	}
	sees, err := s.visibleRecords(ctx, store.ScopedIdentity, ids)
	if err != nil {
		return err
	}
	for i := range people {
		if !sees(people[i].ID) {
			people[i].CurrentRelationshipTemperature = 0
			people[i].PeakRelationshipTemperature = 0
			people[i].PeakRelationshipYear = 0
		}
	}
	return nil
}

// limitRelationshipMembers keeps the linked participants that the caller sees.
func (s *Server) limitRelationshipMembers(ctx context.Context, rows []query.RelationshipRow) error {
	var ids []int64
	for _, row := range rows {
		ids = append(ids, row.MemberIDs...)
	}
	sees, err := s.visibleRecords(ctx, store.ScopedParticipant, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		rows[i].MemberIDs = slices.DeleteFunc(rows[i].MemberIDs, func(id int64) bool { return !sees(id) })
	}
	return nil
}

// authorizeRecord applies scopedRecordOperations to one request. A malformed
// ID is left to the handler, which rejects it.
func (s *Server) authorizeRecord(ctx huma.Context) bool {
	operation := ctx.Operation()
	if operation == nil {
		return true
	}
	record, ok := scopedRecordOperations[operation.OperationID]
	if !ok {
		return true
	}
	id, err := strconv.ParseInt(ctx.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		return true
	}
	if refused := s.recordAccessError(ctx.Context(), record, id); refused != nil {
		writeHumaError(ctx, refused.GetStatus(), refused.ErrorResponse.Error, refused.Message)
		return false
	}
	return true
}

// writeVisibilityError reports a failed visibility lookup of a list.
func (s *Server) writeVisibilityError(w http.ResponseWriter, err error) {
	if s.writeIfContextError(w, err) {
		return
	}
	s.logger.Error("record visibility lookup failed", "error", err)
	writeError(w, http.StatusServiceUnavailable, "scope_unavailable", "Record visibility could not be checked")
}

// keepVisible drops the rows that mention a record the request may not see.
func keepVisible[T any](
	ctx context.Context, s *Server, record store.ScopedRecord, rows []T, ids func(T) []int64,
) ([]T, error) {
	if !principalFromContext(ctx).Scoped() {
		return rows, nil
	}
	var all []int64
	for _, row := range rows {
		all = append(all, ids(row)...)
	}
	sees, err := s.visibleRecords(ctx, record, all)
	if err != nil {
		return nil, err
	}
	kept := make([]T, 0, len(rows))
	for _, row := range rows {
		visible := true
		for _, id := range ids(row) {
			visible = visible && sees(id)
		}
		if visible {
			kept = append(kept, row)
		}
	}
	return kept, nil
}

// visibleNetwork keeps the part of a person network the caller reaches from
// the root through visible people and organizations only.
func (s *Server) visibleNetwork(ctx context.Context, graph store.PersonNetwork) (store.PersonNetwork, error) {
	if !principalFromContext(ctx).Scoped() {
		return graph, nil
	}
	byKind := map[string][]int64{}
	for _, node := range graph.Nodes {
		byKind[node.Kind] = append(byKind[node.Kind], node.EntityID)
	}
	seesPerson, err := s.visibleRecords(ctx, store.ScopedPerson, byKind[networkNodePerson])
	if err != nil {
		return store.PersonNetwork{}, err
	}
	seesOrganization, err := s.visibleRecords(ctx, store.ScopedOrganization, byKind[networkNodeOrganization])
	if err != nil {
		return store.PersonNetwork{}, err
	}
	visible, reached := map[string]bool{}, map[string]bool{}
	for _, node := range graph.Nodes {
		sees := seesOrganization
		if node.Kind == networkNodePerson {
			sees = seesPerson
		}
		visible[node.ID] = sees(node.EntityID)
		if node.Kind == networkNodePerson && node.EntityID == graph.RootPersonID {
			reached[node.ID] = visible[node.ID]
		}
	}
	for grew := true; grew; {
		grew = false
		for _, edge := range graph.Edges {
			if !visible[edge.SourceNodeID] || !visible[edge.TargetNodeID] ||
				reached[edge.SourceNodeID] == reached[edge.TargetNodeID] {
				continue
			}
			reached[edge.SourceNodeID], reached[edge.TargetNodeID] = true, true
			grew = true
		}
	}
	nodes, edges := make([]store.NetworkNode, 0, len(graph.Nodes)), make([]store.NetworkEdge, 0, len(graph.Edges))
	for _, node := range graph.Nodes {
		if reached[node.ID] {
			nodes = append(nodes, node)
		}
	}
	for _, edge := range graph.Edges {
		if reached[edge.SourceNodeID] && reached[edge.TargetNodeID] {
			edges = append(edges, edge)
		}
	}
	graph.Nodes, graph.Edges = nodes, edges
	return graph, nil
}
