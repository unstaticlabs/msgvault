package mcp

import (
	"context"
	"encoding/json/jsontext"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const ToolSearchDocuments = "search_document_attachments"

type DocumentSearcher interface {
	SearchRetainedDocumentText(context.Context, generated.SearchDocumentsQuery) (generated.LegacyOCRSearchResponse, error)
}

func searchDocumentsDefinition() toolDefinition {
	limit := boundedIntegerSchema("Maximum results to return (default 20, max 100)", 1, 100)
	limit.Default = jsontext.Value("20")
	mode := stringSchema("Keyword search (default and auto)",
		"auto", "lexical")
	mode.Default = jsontext.Value(`"lexical"`)
	direction := stringSchema("How the owning message relates to the person",
		"from_person", "to_person", "group")
	definition := readDefinition(
		ToolSearchDocuments,
		"Find words in retained attachment text or its filename. Results link to the original attachment and message. For text newly extracted by Docbank, use search_media.",
		closedObject(map[string]*jsonschema.Schema{
			toolArgQuery: stringSchema("Document content or filename query; terms are ANDed"),
			"source_ids": {
				Type: schemaTypeArray, Description: "Optional source ID scope",
				Items: safeIDSchema("Source ID"),
			},
			"message_types": {
				Type: schemaTypeArray, Description: "Optional containing message type scope",
				Items: stringSchema("Containing message type"),
			},
			toolArgAttachmentID:  safeIDSchema("Optional exact attachment occurrence ID"),
			toolArgMessageID:     safeIDSchema("Optional exact containing message ID"),
			toolArgPersonID:      safeIDSchema("Optional durable person ID"),
			toolArgParticipantID: safeIDSchema("Optional observed participant ID; translated through its durable person when bound"),
			"directions": {
				Type: schemaTypeArray, Description: "Optional union of from_person, to_person, and group; requires a person reference",
				Items: direction,
			},
			toolArgAfter:  stringSchema("Only messages on or after YYYY-MM-DD"),
			toolArgBefore: stringSchema("Only messages before YYYY-MM-DD"),
			toolArgLimit:  limit,
			toolArgCursor: stringSchema("Opaque cursor from the previous page"),
			toolArgMode:   mode,
		}, toolArgQuery),
		outputSchemaFor[generated.LegacyOCRSearchResponse](),
		(*handlers).searchDocuments,
	)
	definition.availability = func(c catalogCapabilities) bool { return c.documentSearch }
	return definition
}

func (h *handlers) searchDocuments(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	text, _ := args[toolArgQuery].(string)
	if strings.TrimSpace(text) == "" {
		return toolErrorResult("query parameter is required"), nil
	}
	if h.documentSearcher == nil {
		return toolErrorResult("Retained document text search requires the daemon."), nil
	}
	query := generated.SearchDocumentsQuery{Q: text}
	var err error
	if query.SourceID, err = positiveInt64ArrayArg(args, "source_ids"); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if query.MessageType, err = stringArrayArg(args, "message_types"); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if query.Direction, err = stringArrayArg(args, "directions"); err != nil {
		return toolErrorResult(err.Error()), nil
	}
	for _, filter := range []struct {
		name   string
		target **int64
	}{
		{toolArgAttachmentID, &query.AttachmentID}, {toolArgMessageID, &query.MessageID},
		{toolArgPersonID, &query.PersonID}, {toolArgParticipantID, &query.ParticipantID},
		{toolArgLimit, &query.Limit},
	} {
		if _, present := args[filter.name]; !present {
			continue
		}
		value, err := positiveInt64Arg(args, filter.name)
		if err != nil || value == 0 {
			return toolErrorResult(filter.name + " must be a positive integer"), nil
		}
		*filter.target = &value
	}
	after, err := getDateArg(args, toolArgAfter)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	before, err := getDateArg(args, toolArgBefore)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if after != nil {
		formatted := after.Format(time.RFC3339)
		query.After = &formatted
	}
	if before != nil {
		formatted := before.Format(time.RFC3339)
		query.Before = &formatted
	}
	if mode, ok := args[toolArgMode].(string); ok {
		query.Mode = &mode
	}
	if cursor, ok := args[toolArgCursor].(string); ok {
		query.Cursor = &cursor
	}

	response, err := h.documentSearcher.SearchRetainedDocumentText(ctx, query)
	if err != nil {
		return dependencyError("search retained document text", err)
	}
	return jsonResult(response)
}
