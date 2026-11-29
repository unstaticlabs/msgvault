package store

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/personscope"
)

var (
	ErrLegacyOCRSearchInvalid     = errors.New("invalid archived OCR search")
	ErrLegacyOCRSearchUnsupported = errors.New("archived OCR supports lexical search only")
)

type LegacyOCRSearchRequest struct {
	Query        string
	Mode         string
	Cursor       string
	Limit        int
	SourceIDs    []int64
	MessageType  []string
	MessageID    int64
	AttachmentID int64
	After        *time.Time
	Before       *time.Time
	Person       *personscope.Scope
}

type LegacyOCRSearchResponse struct {
	Results       []LegacyOCRSearchResult `json:"results"`
	NextCursor    string                  `json:"next_cursor,omitempty"`
	Revision      int                     `json:"revision"`
	EffectiveMode string                  `json:"effective_mode"`
	Truncated     bool                    `json:"truncated,omitempty"`
}

type LegacyOCRSearchResult struct {
	AttachmentID      int64      `json:"attachment_id"`
	MessageID         int64      `json:"message_id"`
	ConversationID    int64      `json:"conversation_id"`
	SourceID          int64      `json:"source_id"`
	SourceMessageID   string     `json:"source_message_id,omitempty"`
	OccurredAt        *time.Time `json:"occurred_at,omitempty"`
	OccurrenceKey     string     `json:"occurrence_key"`
	SourcePartKey     string     `json:"source_part_key,omitempty"`
	Filename          string     `json:"filename,omitempty"`
	ContainingTitle   string     `json:"containing_title,omitempty"`
	MIMEType          string     `json:"mime_type,omitempty"`
	CanonicalBlobHash string     `json:"canonical_blob_hash"`
	ChunkKey          string     `json:"chunk_key"`
	ChunkOrdinal      int        `json:"chunk_ordinal"`
	HeadingPath       []string   `json:"heading_path,omitempty"`
	FirstUnitIndex    int        `json:"first_unit_index"`
	LastUnitIndex     int        `json:"last_unit_index"`
	Excerpt           string     `json:"excerpt"`
	ExcerptStartRune  int        `json:"excerpt_start_rune"`
	HighlightStart    int        `json:"highlight_start"`
	HighlightEnd      int        `json:"highlight_end"`
	ProfileID         string     `json:"profile_id"`
	ExtractionID      string     `json:"extraction_id"`
	Provider          string     `json:"provider"`
	Model             string     `json:"model"`
	MatchedSignals    []string   `json:"matched_signals"`
	Rank              int        `json:"rank"`
	Truncated         bool       `json:"truncated"`
}

// SearchLegacyOCR reads the local paused index. Scope and current ownership,
// attachment identity, liveness and consent all apply before ranking or paging.
func (s *Store) SearchLegacyOCR(ctx context.Context, principal authz.Principal, request LegacyOCRSearchRequest) (LegacyOCRSearchResponse, error) {
	response := LegacyOCRSearchResponse{Results: []LegacyOCRSearchResult{}, Revision: 1, EffectiveMode: "lexical"}
	switch request.Mode {
	case "", "auto", "lexical":
	case "semantic", "hybrid":
		return response, ErrLegacyOCRSearchUnsupported
	default:
		return response, ErrLegacyOCRSearchInvalid
	}
	terms := strings.Fields(request.Query)
	if len(request.Query) > 1024 || len(terms) == 0 || len(terms) > 20 || !utf8.ValidString(request.Query) || strings.ContainsRune(request.Query, 0) || request.Limit < 0 || request.Limit > 100 || request.MessageID < 0 || request.AttachmentID < 0 {
		return response, ErrLegacyOCRSearchInvalid
	}
	for _, id := range request.SourceIDs {
		if id <= 0 {
			return response, ErrLegacyOCRSearchInvalid
		}
	}
	if request.Limit == 0 {
		request.Limit = 20
	}
	offset, err := legacyOCROffset(request.Cursor)
	if err != nil {
		return response, err
	}
	if !principal.Can(authz.RoleViewer) {
		return response, errors.New("archive read access is required")
	}
	sources := principal.RestrictSources(request.SourceIDs)
	if sources != nil && len(sources) == 0 {
		return response, nil
	}
	conditions := []string{LiveMessagesWhere("m", true)}
	contentMatch := legacyOCRMatchAll(s.dialect.UnicodeLowerExpression("c.text"), len(terms))
	filenameMatch := legacyOCRMatchAll(s.dialect.UnicodeLowerExpression("COALESCE(a.filename,'')"), len(terms))
	// Bind the term patterns for the two SELECT expressions before the WHERE arguments.
	patterns := make([]any, 0, len(terms))
	for _, term := range terms {
		patterns = append(patterns, "%"+escapeLike(strings.ToLower(term))+"%")
	}
	args := slices.Concat(patterns, patterns)
	if len(sources) > 0 {
		conditions = append(conditions, `m.source_id IN (`+legacyOCRPlaceholders(len(sources))+`)`)
		for _, source := range sources {
			args = append(args, source)
		}
	}
	if principal.UserID != 0 {
		// Keep the resolver's scope and check the grant again in the same query
		// that fetches excerpts; a revoked last grant is never an empty filter.
		conditions = append(conditions, `EXISTS (SELECT 1 FROM users u WHERE u.id=? AND NOT u.disabled
			AND (u.role='admin' OR EXISTS (SELECT 1 FROM user_sources g WHERE g.user_id=u.id AND g.source_id=m.source_id)))`)
		args = append(args, principal.UserID)
	}
	if len(request.MessageType) > 0 {
		conditions = append(conditions, `m.message_type IN (`+legacyOCRPlaceholders(len(request.MessageType))+`)`)
		for _, kind := range request.MessageType {
			args = append(args, kind)
		}
	}
	if request.MessageID > 0 {
		conditions = append(conditions, "m.id=?")
		args = append(args, request.MessageID)
	}
	if request.AttachmentID > 0 {
		conditions = append(conditions, "a.id=?")
		args = append(args, request.AttachmentID)
	}
	const occurredAt = "COALESCE(m.sent_at, m.received_at, m.internal_date)"
	dateExpr, boundExpr := occurredAt, "?"
	if !s.IsPostgreSQL() {
		// SQLite archives can store different offsets for the same instant.
		dateExpr, boundExpr = "julianday("+occurredAt+")", "julianday(?)"
	}
	if request.After != nil {
		conditions = append(conditions, dateExpr+" >= "+boundExpr)
		args = append(args, request.After.UTC())
	}
	if request.Before != nil {
		conditions = append(conditions, dateExpr+" < "+boundExpr)
		args = append(args, request.Before.UTC())
	}
	if request.Person != nil {
		where, personArgs := personscope.MessagePredicate(*request.Person, "m", "cv")
		conditions = append(conditions, "("+where+")")
		args = append(args, personArgs...)
	}
	query := `WITH candidates AS (
		SELECT a.id AS attachment_id,m.id AS message_id,cv.id AS conversation_id,m.source_id,
			COALESCE(m.source_message_id,'') AS source_message_id,
			` + occurredAt + ` AS occurred_at,
			o.occurrence_key,COALESCE(o.source_part_key,'') AS source_part_key,COALESCE(a.filename,'') AS filename,
			COALESCE(NULLIF(m.subject,''),NULLIF(cv.title,''),'') AS containing_title,
			COALESCE(a.mime_type,'') AS mime_type,o.canonical_blob_hash,c.chunk_key,c.ordinal,c.heading_path,
			c.first_unit_index,c.last_unit_index,c.text,o.profile_id,o.extraction_id,o.provider,o.model,c.truncated,
			` + contentMatch + ` AS content_match, ` + filenameMatch + ` AS filename_match
		FROM usl_legacy_ocr_occurrences o
		JOIN usl_legacy_ocr_consents p ON p.profile_id=o.profile_id AND p.profile_fingerprint=o.profile_fingerprint
			AND p.revoked_at IS NULL
		JOIN usl_legacy_ocr_chunks c ON c.extraction_id=o.extraction_id
		JOIN attachments a ON a.id=o.attachment_id AND a.message_id=o.message_id
			AND COALESCE(a.source_part_key,'')=COALESCE(o.source_part_key,'')
			AND a.attachment_role=o.attachment_role
			AND a.role_source IN ('mime_disposition','provider_explicit','importer_semantics','raw_mime_repair')
			AND (a.content_hash=o.canonical_blob_hash OR (COALESCE(a.content_hash,'')='' AND
				a.storage_path=SUBSTR(o.canonical_blob_hash,1,2)||'/'||o.canonical_blob_hash))
		JOIN messages m ON m.id=o.message_id AND m.source_id=o.source_id
		JOIN conversations cv ON cv.id=m.conversation_id
		WHERE ` + strings.Join(conditions, " AND ") + `
	), matching AS (
		SELECT *, ROW_NUMBER() OVER (
			PARTITION BY occurrence_key ORDER BY content_match DESC,ordinal,extraction_id,chunk_key
		) AS best
		FROM candidates WHERE content_match OR filename_match
	) SELECT attachment_id,message_id,conversation_id,source_id,source_message_id,occurred_at,occurrence_key,source_part_key,
		filename,containing_title,mime_type,canonical_blob_hash,chunk_key,ordinal,heading_path,first_unit_index,last_unit_index,text,
		profile_id,extraction_id,provider,model,truncated,content_match,filename_match
	FROM matching WHERE best=1 ORDER BY message_id DESC,occurrence_key,attachment_id LIMIT ? OFFSET ?`
	args = append(args, request.Limit+1, offset)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return response, fmt.Errorf("search archived OCR: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if len(response.Results) >= request.Limit {
			if next := offset + request.Limit; next <= 10000 {
				response.NextCursor = base64.RawURLEncoding.EncodeToString([]byte("legacy-ocr:" + strconv.Itoa(next)))
			} else {
				response.Truncated = true
			}
			break
		}
		var result LegacyOCRSearchResult
		var occurred nullableTimestamp
		var heading, chunk string
		var matchedContent, matchedFilename bool
		if err := rows.Scan(&result.AttachmentID, &result.MessageID, &result.ConversationID, &result.SourceID, &result.SourceMessageID,
			&occurred, &result.OccurrenceKey, &result.SourcePartKey, &result.Filename, &result.ContainingTitle, &result.MIMEType, &result.CanonicalBlobHash,
			&result.ChunkKey, &result.ChunkOrdinal, &heading, &result.FirstUnitIndex, &result.LastUnitIndex, &chunk, &result.ProfileID, &result.ExtractionID,
			&result.Provider, &result.Model, &result.Truncated, &matchedContent, &matchedFilename); err != nil {
			return response, fmt.Errorf("read archived OCR result: %w", err)
		}
		if err := json.Unmarshal([]byte(heading), &result.HeadingPath); err != nil {
			return response, fmt.Errorf("read archived OCR headings: %w", err)
		}
		result.OccurredAt = optionalTimestamp(occurred)
		var highlightTerm string
		if matchedContent {
			result.MatchedSignals = append(result.MatchedSignals, "content")
			highlightTerm = terms[0]
		}
		if matchedFilename {
			result.MatchedSignals = append(result.MatchedSignals, "filename")
		}
		result.Excerpt, result.ExcerptStartRune, result.HighlightStart, result.HighlightEnd = legacyOCRExcerpt(chunk, highlightTerm)
		result.Rank = offset + len(response.Results) + 1
		response.Results = append(response.Results, result)
	}
	return response, rows.Err()
}

func legacyOCRMatchAll(expression string, terms int) string {
	predicate := expression + ` LIKE ? ESCAPE '\'`
	return "(" + predicate + strings.Repeat(" AND "+predicate, terms-1) + ")"
}

func legacyOCRPlaceholders(n int) string { return strings.Repeat("?,", n-1) + "?" }

func legacyOCROffset(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	if len(cursor) > 32 {
		return 0, ErrLegacyOCRSearchInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, ErrLegacyOCRSearchInvalid
	}
	value, found := strings.CutPrefix(string(decoded), "legacy-ocr:")
	offset, err := strconv.Atoi(value)
	if !found || err != nil || offset < 1 || offset > 10000 {
		return 0, ErrLegacyOCRSearchInvalid
	}
	return offset, nil
}

func legacyOCRExcerpt(value, term string) (string, int, int, int) {
	lower, search := strings.ToLower(value), strings.ToLower(term)
	start, matchStart, matchEnd := 0, 0, 0
	const excerptSize = 320
	if before, _, found := strings.Cut(lower, search); found {
		matchStart = utf8.RuneCountInString(before)
		start = max(0, matchStart-excerptSize/3)
		matchEnd = matchStart + utf8.RuneCountInString(search)
	}
	chars := []rune(value)
	end := min(len(chars), start+excerptSize)
	return string(chars[start:end]), start, matchStart - start, min(end, matchEnd) - start
}
