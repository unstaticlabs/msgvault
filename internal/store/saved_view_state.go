package store

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/jsonexact"
)

// Version-1 Saved View vocabulary. Every value a definition may carry must be
// executable through the Explore contract, so the store rejects anything the
// daemon could not run rather than persisting a view no surface can open.
var (
	// SavedViewFilterAliases map legacy v1 filter field names onto the
	// Explore dimensions they execute against. Definitions keep the alias;
	// SavedViewFilterDimension resolves it at execution time.
	SavedViewFilterAliases = map[string]string{
		"source_id":      explorecatalog.FilterSource,
		"participant_id": explorecatalog.FilterParticipant,
	}
	SavedViewFilterOperators = []string{"eq", "in"}
	// SavedViewColumns are the Web UI's selectable result columns. They shape
	// rendering only and never reach an Explore request.
	SavedViewColumns = []string{"kind", "people", "title", "excerpt", "time", "attachments", "size"}
)

// savedViewStateFields are the canonical state's top-level members. An
// explicit null for any of them is rejected because a typed decoder would
// otherwise treat it like an absent field and store a quietly different
// definition.
var savedViewStateFields = []string{
	"query", "search_mode", "filters", "grouping", "presentation", "sort", "columns", "inspector_pinned",
}

// SavedViewFilterFields returns every filter field a v1 definition may name:
// the Explore dimensions followed by the legacy aliases.
func SavedViewFilterFields() []string {
	return append(explorecatalog.FilterDimensions(), slices.Sorted(maps.Keys(SavedViewFilterAliases))...)
}

// SavedViewFilterDimension maps a v1 filter field, including legacy aliases,
// onto the Explore dimension it executes against.
func SavedViewFilterDimension(field string) string {
	if dimension, ok := SavedViewFilterAliases[field]; ok {
		return dimension
	}
	return field
}

// ValidateSavedViewStateJSON checks raw canonical state for the shape rules a
// typed decoder cannot see: exact key spellings, one JSON object, and no
// explicit nulls. Clients that decode the state into a typed request must run
// this first; the store runs it before persisting.
func ValidateSavedViewStateJSON(raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isJSONNull(trimmed) {
		return fmt.Errorf("%w: canonical state must be a JSON object", ErrSavedViewInvalidState)
	}
	if err := jsonexact.Validate(trimmed, SavedViewStateEnvelope{}); err != nil {
		return fmt.Errorf("%w: %w", ErrSavedViewInvalidState, err)
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return fmt.Errorf("%w: canonical state must be a JSON object", ErrSavedViewInvalidState)
	}
	for _, name := range savedViewStateFields {
		if value, present := fields[name]; present && isJSONNull(value) {
			return fmt.Errorf("%w: %s must not be null", ErrSavedViewInvalidState, name)
		}
	}
	rawFilters, present := fields["filters"]
	if !present {
		return nil
	}
	// A filters value of the wrong shape decodes to nothing here and is
	// reported by the typed decoder that runs next; this pass only looks for
	// nulls that decoder would erase.
	var filters []struct {
		Values []jsontext.Value `json:"values"`
	}
	_ = json.Unmarshal(rawFilters, &filters)
	for i, filter := range filters {
		for j, value := range filter.Values {
			if isJSONNull(value) {
				return fmt.Errorf("%w: filters[%d].values[%d] must not be null", ErrSavedViewInvalidState, i, j)
			}
		}
	}
	return nil
}

// ValidateSavedViewState checks a decoded v1 definition against the
// executable vocabulary. Errors wrap ErrSavedViewInvalidState.
func ValidateSavedViewState(state SavedViewStateEnvelope) error {
	if err := validateSavedViewState(state); err != nil {
		return fmt.Errorf("%w: %w", ErrSavedViewInvalidState, err)
	}
	return nil
}

func validateSavedViewState(state SavedViewStateEnvelope) error {
	for i, filter := range state.Filters {
		if err := validateSavedViewFilter(filter); err != nil {
			return fmt.Errorf("filters[%d]%w", i, err)
		}
	}
	if err := validateSavedViewFilterSet(state.Filters); err != nil {
		return err
	}
	if state.SearchMode != "" && !explorecatalog.IsSearchMode(state.SearchMode) {
		return fmt.Errorf("search_mode %q is not supported", state.SearchMode)
	}
	for i, grouping := range state.Grouping {
		if !explorecatalog.IsGroupingDimension(grouping) {
			return fmt.Errorf("grouping[%d] %q is not a supported analytical dimension", i, grouping)
		}
	}
	if state.Presentation != "" && !explorecatalog.IsPresentation(state.Presentation) {
		return fmt.Errorf("presentation %q is not supported", state.Presentation)
	}
	for i, sort := range state.Sort {
		if !explorecatalog.IsEntrySort(sort.Field, sort.Direction) {
			return fmt.Errorf("sort[%d] must be %s %s", i, explorecatalog.EntrySortField,
				strings.Join(explorecatalog.EntrySortDirections(), " or "))
		}
	}
	for i, column := range state.Columns {
		if !slices.Contains(SavedViewColumns, column) {
			return fmt.Errorf("columns[%d] %q is not a supported column", i, column)
		}
	}
	return nil
}

func validateSavedViewFilter(filter SavedViewFilter) error {
	if err := explorecatalog.ValidateMailboxStates(filter.Field, filter.Values); err != nil {
		return err
	}
	if !explorecatalog.IsFilterDimension(SavedViewFilterDimension(filter.Field)) {
		return fmt.Errorf(".field %q is not a supported filter dimension", filter.Field)
	}
	if !slices.Contains(SavedViewFilterOperators, filter.Operator) {
		return fmt.Errorf(".operator must be %s", strings.Join(SavedViewFilterOperators, " or "))
	}
	if len(filter.Values) == 0 {
		return errors.New(".values must not be empty")
	}
	for j, value := range filter.Values {
		// An identity filter's third value is its direction, where empty means any.
		if strings.TrimSpace(value) == "" && (SavedViewFilterDimension(filter.Field) != "identity" || j != 2) {
			return fmt.Errorf(".values[%d] must not be empty", j)
		}
	}
	return nil
}

// validateSavedViewFilterSet checks the value shapes and combinations the
// shared dimension catalog cannot express: single-use dimensions, identity
// bound to one source, related-email handling needing its row unit, positive
// source and participant IDs, RFC3339 bounds and deletion states.
func validateSavedViewFilterSet(filters []SavedViewFilter) error {
	seen := map[string]bool{}
	var identityValues, sourceValues []string
	for i, filter := range filters {
		dimension := string(SavedViewFilterDimension(filter.Field))
		if dimension != "account" && dimension != "participant" && dimension != "domain" && dimension != "mailing_list" {
			if seen[dimension] {
				return fmt.Errorf("filter dimension %q may appear only once", dimension)
			}
			seen[dimension] = true
		}
		if dimension == "source" {
			sourceValues = filter.Values
		}
		if dimension == "identity" {
			identityValues = filter.Values
			if len(identityValues) != 3 {
				return fmt.Errorf("filters[%d] identity requires source ID, identifier and direction", i)
			}
			id, err := strconv.ParseInt(identityValues[0], 10, 64)
			if err != nil || id < 1 {
				return fmt.Errorf("filters[%d] identity requires a positive source ID", i)
			}
			if !slices.Contains([]string{"", "any", "sender", "recipient"}, identityValues[2]) {
				return fmt.Errorf("filters[%d] identity direction accepts any, sender or recipient", i)
			}
		}
		for _, value := range filter.Values {
			switch dimension {
			case "handling_state":
				if !slices.Contains([]string{"handled", "actionable", EmailWorkUnknown}, value) {
					return fmt.Errorf("filters[%d] handling_state accepts handled, actionable or unknown", i)
				}
			case "row_unit":
				if len(filter.Values) != 1 || value != "email_work_item" {
					return fmt.Errorf("filters[%d] row_unit accepts email_work_item", i)
				}
			case "source", "participant":
				id, err := strconv.ParseInt(value, 10, 64)
				if err != nil || id < 1 {
					return fmt.Errorf("filters[%d] %s requires positive integer IDs; resolve email addresses to participant IDs first", i, dimension)
				}
			case "after", "before":
				if len(filter.Values) != 1 {
					return fmt.Errorf("filters[%d] %s requires one timestamp", i, dimension)
				}
				if _, err := time.Parse(time.RFC3339, value); err != nil {
					return fmt.Errorf("filters[%d] %s requires an RFC3339 timestamp", i, dimension)
				}
			case "deletion":
				if len(filter.Values) != 1 || (value != "active" && value != "deleted") {
					return fmt.Errorf("filters[%d] deletion accepts active or deleted", i)
				}
			}
		}
	}
	if seen["handling_state"] && !seen["row_unit"] {
		return errors.New("handling_state requires row_unit email_work_item")
	}
	if identityValues != nil {
		if len(sourceValues) != 1 {
			return errors.New("identity requires exactly one matching source filter")
		}
		sourceID, err := strconv.ParseInt(sourceValues[0], 10, 64)
		identityID, identityErr := strconv.ParseInt(identityValues[0], 10, 64)
		if err != nil || identityErr != nil || sourceID != identityID {
			return errors.New("identity requires exactly one matching source filter")
		}
	}
	return nil
}

func isJSONNull(value []byte) bool {
	return bytes.Equal(bytes.TrimSpace(value), []byte("null"))
}
