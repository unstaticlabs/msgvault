package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/store"
)

type legacyOCRSearchStore interface {
	SearchLegacyOCR(ctx context.Context, principal authz.Principal, request store.LegacyOCRSearchRequest) (store.LegacyOCRSearchResponse, error)
}

func (s *Server) registerDocumentSearchRoute(api huma.API) {
	registerAPIV1RawHumaJSONRouteWithErrors[store.LegacyOCRSearchResponse](api, "searchDocuments", http.MethodGet,
		"/documents/search", "Search retained extracted attachment text by keyword",
		s.mediaSearchGuard("document search", s.handleDocumentSearch),
		http.StatusBadRequest, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable)
}

func (s *Server) handleDocumentSearch(w http.ResponseWriter, r *http.Request) {
	principal := s.requestPrincipal(r)
	if !principal.Can(authz.RoleViewer) {
		writeError(w, http.StatusForbidden, "forbidden", "Archive read access is required.")
		return
	}
	searcher, ok := s.store.(legacyOCRSearchStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "document_search_unavailable", "Archived attachment search is unavailable.")
		return
	}
	request, err := readLegacyOCRSearch(r)
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	if request.Mode == "semantic" || request.Mode == "hybrid" {
		writeError(w, http.StatusServiceUnavailable, "semantic_search_unavailable", "Archived attachment text can be searched by keyword.")
		return
	}
	personID, personSet, err := queryInt64(r, "person_id")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	participantID, participantSet, err := queryInt64(r, "participant_id")
	if err != nil {
		s.rejectBadParam(w, err)
		return
	}
	var directions []personscope.Direction
	for _, value := range r.URL.Query()["direction"] {
		for direction := range strings.SplitSeq(value, ",") {
			directions = append(directions, personscope.Direction(strings.TrimSpace(direction)))
		}
	}
	if (personSet && (personID <= 0 || participantSet)) || (participantSet && participantID <= 0) ||
		(len(directions) != 0 && !personSet && !participantSet) {
		s.rejectBadParam(w, errors.New("choose one positive person or participant ID before specifying direction"))
		return
	}
	if personSet || participantSet {
		reference := resolver.Reference{Kind: resolver.ReferencePerson, ID: personID}
		if participantSet {
			reference = resolver.Reference{Kind: resolver.ReferenceParticipant, ID: participantID}
		}
		resolved, err := resolver.Resolve(r.Context(), s.store, reference, directions)
		if err != nil {
			s.writePersonScopeError(w, reference, err, "document")
			return
		}
		request.Person = &resolved.Scope
	}
	response, err := searcher.SearchLegacyOCR(r.Context(), principal, request)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, response)
	case s.writeIfContextError(w, err):
	case errors.Is(err, store.ErrLegacyOCRSearchUnsupported):
		writeError(w, http.StatusServiceUnavailable, "semantic_search_unavailable", "Archived attachment text can be searched by keyword.")
	case errors.Is(err, store.ErrLegacyOCRSearchInvalid):
		writeError(w, http.StatusBadRequest, "invalid_document_search", err.Error())
	default:
		s.logger.Error("search archived attachment text", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Archived attachment search failed.")
	}
}

func readLegacyOCRSearch(r *http.Request) (store.LegacyOCRSearchRequest, error) {
	query := r.URL.Query()
	request := store.LegacyOCRSearchRequest{Query: query.Get("q"), Mode: query.Get("mode"), Cursor: query.Get("cursor")}
	var err error
	if request.SourceIDs, _, err = queryInt64s(r, "source_id"); err != nil {
		return request, err
	}
	if request.Limit, _, err = queryInt(r, "limit"); err != nil {
		return request, err
	}
	if request.AttachmentID, _, err = queryInt64(r, "attachment_id"); err != nil {
		return request, err
	}
	if request.MessageID, _, err = queryInt64(r, "message_id"); err != nil {
		return request, err
	}
	for _, raw := range query["message_type"] {
		for kind := range strings.SplitSeq(raw, ",") {
			request.MessageType = append(request.MessageType, strings.TrimSpace(kind))
		}
	}
	if value, found, err := queryDate(r, "after"); err != nil {
		return request, err
	} else if found {
		request.After = &value
	}
	if value, found, err := queryDate(r, "before"); err != nil {
		return request, err
	} else if found {
		request.Before = &value
	}
	if request.After != nil && request.Before != nil && !request.After.Before(*request.Before) {
		return request, errors.New("the end date must be after the start date")
	}
	if _, found, err := queryInt(r, "candidate_limit"); err != nil {
		return request, err
	} else if found {
		return request, errors.New("candidate_limit is unavailable for archived OCR")
	}
	return request, nil
}
