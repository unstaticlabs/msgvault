package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

// ErrScopeRequiresSource is returned by the text views when a caller who may
// see several sources asks for a view that can only be filtered to one.
var ErrScopeRequiresSource = errors.New("this view covers one source at a time; pass source_id")

// ErrScopedSQL is returned when a scoped caller reaches the raw SQL query
// path, which cannot be confined to a set of sources.
var ErrScopedSQL = errors.New("raw SQL queries are not available to scoped callers")

// noVisibleSource is an ID no source can have. It is substituted for an empty
// scope so every engine runs its normal query and returns a well-formed empty
// result instead of interpreting "no filter" as "every source".
const noVisibleSource int64 = -1

// groupByParticipant is the grouping dimension whose keys are participant IDs.
const groupByParticipant = "participant"

// NewScopedEngine confines every query on inner to the given sources. The
// wrapper exposes exactly the optional interfaces inner implements, so
// capability detection in callers keeps working; TestScopedEngineParity
// enforces that for the production engines. It shows no curated person name;
// NewScopedEngineWithPeople shows those that the archive store admits.
func NewScopedEngine(inner Engine, visible []int64) Engine {
	return NewScopedEngineWithPeople(inner, visible, nil, nil)
}

// NewScopedEngineWithPeople is NewScopedEngine with the rule that decides which
// people the caller may read in full, and the one that groups the transcripts
// of a meeting. Without the second, each transcript is a meeting of its own.
func NewScopedEngineWithPeople(inner Engine, visible []int64, people PeopleVisibility, meetings MeetingGrouper) Engine {
	base := &scopedEngine{inner: inner, visiblePeople: people, meetings: meetings, visible: slices.Clone(visible), set: make(map[int64]struct{}, len(visible))}
	for _, id := range visible {
		base.set[id] = struct{}{}
	}
	if live, ok := inner.(LiveExplorer); ok {
		if _, isCache := inner.(Explorer); !isCache {
			return &scopedLiveExploreEngine{scopedTextEngine: &scopedTextEngine{scopedEngine: base}, live: live}
		}
	}
	if _, ok := inner.(Explorer); ok {
		analytical := &scopedAnalyticalEngine{scopedTextEngine: &scopedTextEngine{scopedEngine: base}}
		if _, ok := inner.(EmailWorkExplorer); ok {
			return &scopedEmailWorkEngine{scopedAnalyticalEngine: analytical}
		}
		return analytical
	}
	if _, ok := inner.(TextEngine); ok {
		return &scopedTextEngine{scopedEngine: base}
	}
	return base
}

type scopedEngine struct {
	inner   Engine
	visible []int64
	set     map[int64]struct{}
	// visiblePeople is nil when nothing can decide on curated names.
	visiblePeople PeopleVisibility
	// meetings is nil when nothing can decide on the groups of transcripts.
	meetings MeetingGrouper
}

func (s *scopedEngine) sees(id int64) bool {
	_, ok := s.set[id]
	return ok
}

// restrict intersects a requested source set with the visible one. A nil
// request means "everything", which becomes the visible set; an intersection
// with nothing left becomes the impossible source.
func (s *scopedEngine) restrict(requested []int64) []int64 {
	var out []int64
	if requested == nil {
		out = slices.Clone(s.visible)
	} else {
		out = make([]int64, 0, len(requested))
		for _, id := range requested {
			if s.sees(id) {
				out = append(out, id)
			}
		}
	}
	if len(out) == 0 {
		return []int64{noVisibleSource}
	}
	return out
}

// scopeContext carries this engine's sources to the readers that resolve a
// message's related rows (imported links, alternate representations) from the
// context rather than from a filter argument. An outer scope can only narrow
// it; an empty set stays empty.
func (s *scopedEngine) scopeContext(ctx context.Context) context.Context {
	ids := slices.Clone(s.visible)
	if ids == nil {
		ids = []int64{}
	}
	if sourcescope.Restricted(ctx) {
		outer := sourcescope.IDs(ctx)
		ids = slices.DeleteFunc(ids, func(id int64) bool { return !slices.Contains(outer, id) })
	}
	ctx = sourcescope.WithSourceIDs(ctx, ids)
	return context.WithValue(ctx, meetingGrouperKey{}, s.meetings)
}

func (s *scopedEngine) restrictFilter(filter MessageFilter) MessageFilter {
	requested := filter.SourceIDs
	if requested == nil && filter.SourceID != nil {
		requested = []int64{*filter.SourceID}
	}
	filter.SourceIDs = s.restrict(requested)
	filter.SourceID = nil
	return filter
}

func (s *scopedEngine) restrictAggregate(opts AggregateOptions) AggregateOptions {
	requested := opts.SourceIDs
	if requested == nil && opts.SourceID != nil {
		requested = []int64{*opts.SourceID}
	}
	opts.SourceIDs = s.restrict(requested)
	opts.SourceID = nil
	return opts
}

func (s *scopedEngine) restrictStats(opts StatsOptions) StatsOptions {
	requested := opts.SourceIDs
	if requested == nil && opts.SourceID != nil {
		requested = []int64{*opts.SourceID}
	}
	opts.SourceIDs = s.restrict(requested)
	opts.SourceID = nil
	return opts
}

func (s *scopedEngine) restrictQuery(q *search.Query) *search.Query {
	if q == nil {
		q = &search.Query{}
	}
	clone := *q
	clone.AccountIDs = s.restrict(q.AccountIDs)
	return &clone
}

func (s *scopedEngine) restrictContext(analytical Context) Context {
	analytical.SourceIDs = s.restrict(analytical.SourceIDs)
	if analytical.RowUnit == RowUnitEmailWork {
		visible := slices.Clone(s.visible)
		slices.Sort(visible)
		visible = slices.Compact(visible)
		analytical.WorkAuthorityKey = fmt.Sprintf("%s|visible:%v", analytical.WorkAuthorityKey, visible)
	}
	return analytical
}

// identityScoper reads the linked identities as the sources of a request show
// them.
type identityScoper interface {
	visibleIdentities(ctx context.Context, participantIDs []int64) (map[int64]visibleIdentity, error)
	shownNamesContext(ctx context.Context, visible PeopleVisibility) (context.Context, error)
}

// peopleContext is scopeContext for the readers that name people.
func (s *scopedEngine) peopleContext(ctx context.Context) (context.Context, error) {
	ctx = s.scopeContext(ctx)
	if scoper, ok := s.inner.(identityScoper); ok {
		return scoper.shownNamesContext(ctx, s.visiblePeople)
	}
	return ctx, nil
}

func (s *scopedEngine) identities(ctx context.Context, ids []int64) (map[int64]visibleIdentity, error) {
	scoper, ok := s.inner.(identityScoper)
	if !ok || len(ids) == 0 {
		return map[int64]visibleIdentity{}, nil
	}
	return scoper.visibleIdentities(s.scopeContext(ctx), ids)
}

// restrictExplore confines a request to the visible sources. A filter on a
// participant that the caller does not see matches nothing, as for one that
// does not exist: the inner engine would widen it to its linked participants.
func (s *scopedEngine) restrictExplore(ctx context.Context, request ExploreRequest) (ExploreRequest, error) {
	request.Context = s.restrictContext(request.Context)
	ids := slices.Concat(append([][]int64{request.Context.ParticipantIDs}, request.Context.AdditionalParticipantGroups...)...)
	identities, err := s.identities(ctx, ids)
	if err != nil {
		return request, err
	}
	keep := func(group []int64) []int64 {
		if group == nil {
			return nil
		}
		kept := make([]int64, len(group))
		for i, id := range group {
			kept[i] = noVisibleParticipant
			if identities[id].Seen {
				kept[i] = id
			}
		}
		return kept
	}
	request.Context.ParticipantIDs = keep(request.Context.ParticipantIDs)
	groups := request.Context.AdditionalParticipantGroups
	request.Context.AdditionalParticipantGroups = slices.Clone(groups)
	for i, group := range groups {
		request.Context.AdditionalParticipantGroups[i] = keep(group)
	}
	return request, nil
}

// restrictSingle handles the text views, which filter to one source: a
// requested source must be visible, and a caller who sees exactly one source
// gets it by default. A caller who sees several must name one.
func (s *scopedEngine) restrictSingle(requested *int64) (*int64, error) {
	if requested != nil {
		if s.sees(*requested) {
			return requested, nil
		}
		none := noVisibleSource
		return &none, nil
	}
	switch len(s.visible) {
	case 0:
		none := noVisibleSource
		return &none, nil
	case 1:
		only := s.visible[0]
		return &only, nil
	}
	return nil, ErrScopeRequiresSource
}

func (s *scopedEngine) restrictTextFilter(filter TextFilter) (TextFilter, error) {
	source, err := s.restrictSingle(filter.SourceID)
	if err != nil {
		return filter, err
	}
	filter.SourceID = source
	return filter, nil
}

func (s *scopedEngine) visibleSummaries(rows []MessageSummary) []MessageSummary {
	out := make([]MessageSummary, 0, len(rows))
	for _, row := range rows {
		if s.sees(row.SourceID) {
			out = append(out, row)
		}
	}
	return out
}

// --- Engine ------------------------------------------------------------------

func (s *scopedEngine) Aggregate(ctx context.Context, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	return s.inner.Aggregate(ctx, groupBy, s.restrictAggregate(opts))
}

func (s *scopedEngine) SubAggregate(ctx context.Context, filter MessageFilter, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	return s.inner.SubAggregate(ctx, s.restrictFilter(filter), groupBy, s.restrictAggregate(opts))
}

func (s *scopedEngine) ListMessages(ctx context.Context, filter MessageFilter) ([]MessageSummary, error) {
	return s.inner.ListMessages(ctx, s.restrictFilter(filter))
}

func (s *scopedEngine) GetMessage(ctx context.Context, id int64) (*MessageDetail, error) {
	message, err := s.inner.GetMessage(s.scopeContext(ctx), id)
	if err != nil || message == nil || !s.sees(message.SourceID) {
		return nil, err
	}
	return message, nil
}

func (s *scopedEngine) GetMessageBySourceID(ctx context.Context, sourceMessageID string, sourceIDs []int64) (*MessageDetail, error) {
	message, err := s.inner.GetMessageBySourceID(s.scopeContext(ctx), sourceMessageID, s.restrict(sourceIDs))
	if err != nil || message == nil || !s.sees(message.SourceID) {
		return nil, err
	}
	return message, nil
}

// GetAttachment and GetAttachmentsByHash are deliberately unscoped at this
// layer: attachment blobs are content-addressed and shared across sources. The
// HTTP route /attachments/{hash}/content filters its candidates to the sources
// the user can see and answers 404 otherwise; /cli/attachment still serves by
// hash.
func (s *scopedEngine) GetAttachment(ctx context.Context, id int64) (*AttachmentInfo, error) {
	return s.inner.GetAttachment(ctx, id)
}

func (s *scopedEngine) GetAttachmentsByHash(ctx context.Context, contentHash string) ([]AttachmentInfo, error) {
	return s.inner.GetAttachmentsByHash(ctx, contentHash)
}

func (s *scopedEngine) GetMessageRaw(ctx context.Context, id int64) ([]byte, error) {
	ctx = s.scopeContext(ctx)
	message, err := s.inner.GetMessage(ctx, id)
	if err != nil {
		return nil, err
	}
	if message == nil || !s.sees(message.SourceID) {
		return nil, nil
	}
	return s.inner.GetMessageRaw(ctx, id)
}

func (s *scopedEngine) GetMessageSummariesByIDs(ctx context.Context, ids []int64) ([]MessageSummary, error) {
	rows, err := s.inner.GetMessageSummariesByIDs(s.scopeContext(ctx), ids)
	if err != nil {
		return nil, err
	}
	return s.visibleSummaries(rows), nil
}

func (s *scopedEngine) Search(ctx context.Context, q *search.Query, limit, offset int) ([]MessageSummary, error) {
	return s.inner.Search(ctx, s.restrictQuery(q), limit, offset)
}

func (s *scopedEngine) SearchDeep(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) ([]MessageSummary, error) {
	return s.inner.SearchDeep(ctx, s.restrictQuery(q), s.restrictFilter(filter), limit, offset)
}

func (s *scopedEngine) SearchDeepWithStats(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error) {
	return s.inner.SearchDeepWithStats(ctx, s.restrictQuery(q), s.restrictFilter(filter), limit, offset)
}

func (s *scopedEngine) SearchFast(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) ([]MessageSummary, error) {
	return s.inner.SearchFast(ctx, s.restrictQuery(q), s.restrictFilter(filter), limit, offset)
}

func (s *scopedEngine) SearchFastCount(ctx context.Context, q *search.Query, filter MessageFilter) (int64, error) {
	return s.inner.SearchFastCount(ctx, s.restrictQuery(q), s.restrictFilter(filter))
}

func (s *scopedEngine) SearchFastWithStats(ctx context.Context, q *search.Query, queryStr string,
	filter MessageFilter, statsGroupBy ViewType, limit, offset int) (*SearchFastResult, error) {
	return s.inner.SearchFastWithStats(ctx, s.restrictQuery(q), queryStr, s.restrictFilter(filter), statsGroupBy, limit, offset)
}

func (s *scopedEngine) GetDeletionTargetsByFilter(ctx context.Context, filter MessageFilter) ([]DeletionTarget, error) {
	return s.inner.GetDeletionTargetsByFilter(ctx, s.restrictFilter(filter))
}

func (s *scopedEngine) SearchByDomains(ctx context.Context, domains []string, after, before *time.Time, limit, offset int, sourceIDs []int64) (DomainSearchResult, error) {
	result, err := s.inner.SearchByDomains(ctx, domains, after, before, limit, offset, s.restrict(sourceIDs))
	if err != nil {
		return DomainSearchResult{}, err
	}
	result.Messages = s.visibleSummaries(result.Messages)
	return result, nil
}

func (s *scopedEngine) ListAccounts(ctx context.Context) ([]AccountInfo, error) {
	accounts, err := s.inner.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AccountInfo, 0, len(accounts))
	for _, account := range accounts {
		if s.sees(account.ID) {
			out = append(out, account)
		}
	}
	return out, nil
}

func (s *scopedEngine) GetTotalStats(ctx context.Context, opts StatsOptions) (*TotalStats, error) {
	return s.inner.GetTotalStats(ctx, s.restrictStats(opts))
}

// Close is a no-op: the wrapper is built per request over a shared engine.
func (s *scopedEngine) Close() error { return nil }

// --- text, deletion, and body-search tier ------------------------------------

type scopedTextEngine struct {
	*scopedEngine
}

func (s *scopedTextEngine) text() TextEngine {
	engine, _ := s.inner.(TextEngine)
	return engine
}

func (s *scopedTextEngine) ListConversations(ctx context.Context, filter TextFilter) ([]ConversationRow, error) {
	filter, err := s.restrictTextFilter(filter)
	if err != nil {
		return nil, err
	}
	return s.text().ListConversations(ctx, filter)
}

func (s *scopedTextEngine) TextAggregate(ctx context.Context, viewType TextViewType, opts TextAggregateOptions) ([]AggregateRow, error) {
	source, err := s.restrictSingle(opts.SourceID)
	if err != nil {
		return nil, err
	}
	opts.SourceID = source
	return s.text().TextAggregate(ctx, viewType, opts)
}

func (s *scopedTextEngine) ListConversationMessages(ctx context.Context, convID int64, filter TextFilter) ([]MessageSummary, error) {
	filter, err := s.restrictTextFilter(filter)
	if err != nil {
		return nil, err
	}
	rows, err := s.text().ListConversationMessages(ctx, convID, filter)
	if err != nil {
		return nil, err
	}
	return s.visibleSummaries(rows), nil
}

func (s *scopedTextEngine) TextSearch(
	ctx context.Context, query string, sourceID *int64, limit, offset int,
) ([]MessageSummary, error) {
	rows, err := s.text().TextSearch(ctx, query, sourceID, limit, offset)
	if err != nil {
		return nil, err
	}
	return s.visibleSummaries(rows), nil
}

func (s *scopedTextEngine) GetTextStats(ctx context.Context, opts TextStatsOptions) (*TotalStats, error) {
	source, err := s.restrictSingle(opts.SourceID)
	if err != nil {
		return nil, err
	}
	opts.SourceID = source
	return s.text().GetTextStats(ctx, opts)
}

func (s *scopedTextEngine) snapshots() TextSnapshotReader {
	reader, _ := s.inner.(TextSnapshotReader)
	return reader
}

func (s *scopedTextEngine) ListConversationsSnapshot(ctx context.Context, filter TextFilter) ([]ConversationRow, string, error) {
	filter, err := s.restrictTextFilter(filter)
	if err != nil {
		return nil, "", err
	}
	return s.snapshots().ListConversationsSnapshot(ctx, filter)
}

func (s *scopedTextEngine) ListConversationMessagesSnapshot(ctx context.Context, conversationID int64, filter TextFilter) ([]MessageSummary, string, error) {
	filter, err := s.restrictTextFilter(filter)
	if err != nil {
		return nil, "", err
	}
	rows, revision, err := s.snapshots().ListConversationMessagesSnapshot(ctx, conversationID, filter)
	if err != nil {
		return nil, "", err
	}
	return s.visibleSummaries(rows), revision, nil
}

func (s *scopedTextEngine) TextSnapshotRevision(ctx context.Context, scope TextSnapshotScope) (string, error) {
	reader, ok := s.inner.(interface {
		TextSnapshotRevision(ctx context.Context, scope TextSnapshotScope) (string, error)
	})
	if !ok {
		return "", ErrNotImplemented
	}
	filter, err := s.restrictTextFilter(scope.Filter)
	if err != nil {
		return "", err
	}
	scope.Filter = filter
	return reader.TextSnapshotRevision(ctx, scope)
}

func (s *scopedTextEngine) GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error) {
	resolver, ok := s.inner.(interface {
		GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error)
	})
	if !ok {
		return nil, ErrNotImplemented
	}
	targets, err := resolver.GetDeletionTargetsByMessageIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]DeletionTarget, 0, len(targets))
	for _, target := range targets {
		if s.sees(target.SourceID) {
			out = append(out, target)
		}
	}
	return out, nil
}

func (s *scopedTextEngine) GetDeletionTargetsBySearch(ctx context.Context, searchQuery *search.Query, filter MessageFilter, mode DeletionSearchMode) ([]DeletionTarget, error) {
	resolver, ok := s.inner.(DeletionTargetSearchResolver)
	if !ok {
		return nil, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsBySearch(ctx, s.restrictQuery(searchQuery), s.restrictFilter(filter), mode)
}

func (s *scopedTextEngine) GetDeletionTargetsBySearchBounded(ctx context.Context, searchQuery *search.Query, filter MessageFilter, mode DeletionSearchMode, maxResults int) ([]DeletionTarget, int, error) {
	resolver, ok := s.inner.(BoundedDeletionTargetSearchResolver)
	if !ok {
		return nil, 0, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsBySearchBounded(ctx, s.restrictQuery(searchQuery), s.restrictFilter(filter), mode, maxResults)
}

func (s *scopedTextEngine) GetDeletionTargetsByAggregateSearch(ctx context.Context, searchQuery string, filter MessageFilter, groupBy ViewType, key string) ([]DeletionTarget, error) {
	resolver, ok := s.inner.(DeletionTargetAggregateSearchResolver)
	if !ok {
		return nil, ErrNotImplemented
	}
	return resolver.GetDeletionTargetsByAggregateSearch(ctx, searchQuery, s.restrictFilter(filter), groupBy, key)
}

func (s *scopedTextEngine) SearchMessageBodies(ctx context.Context, query *search.Query, limit, offset int) (*SearchFastResult, error) {
	searcher, ok := s.inner.(MessageBodySearcher)
	if !ok {
		return nil, ErrNotImplemented
	}
	return searcher.SearchMessageBodies(ctx, s.restrictQuery(query), limit, offset)
}

// --- analytical tier (DuckDB) --------------------------------------------------

type scopedAnalyticalEngine struct {
	*scopedTextEngine
}

func (s *scopedAnalyticalEngine) explorer() Explorer {
	explorer, _ := s.inner.(Explorer)
	return explorer
}

func (s *scopedAnalyticalEngine) Explore(ctx context.Context, request ExploreRequest) (*ExploreResponse, error) {
	request, err := s.restrictExplore(ctx, request)
	if err != nil {
		return nil, err
	}
	return s.explorer().Explore(s.scopeContext(ctx), request)
}

func (s *scopedAnalyticalEngine) ExploreCoverage(ctx context.Context, request ExploreCoverageRequest, visit func(messageIDs []int64) error) (*ExploreCoverageResult, error) {
	explore, err := s.restrictExplore(ctx, ExploreRequest{Context: request.Context})
	if err != nil {
		return nil, err
	}
	request.Context = explore.Context
	return s.explorer().ExploreCoverage(s.scopeContext(ctx), request, visit)
}

func (s *scopedAnalyticalEngine) ExploreGroups(ctx context.Context, request ExploreGroupRequest) (*ExploreGroupResponse, error) {
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	participants := request.Dimension == groupByParticipant
	if id, err := strconv.ParseInt(request.GroupKey, 10, 64); err == nil && participants {
		// Any visible participant of an identity selects its group.
		identities, err := s.identities(ctx, []int64{id})
		if err != nil {
			return nil, err
		}
		if identity := identities[id]; identity.Seen {
			id = identity.PersonID
		} else {
			id = noVisibleParticipant
		}
		request.GroupKey = strconv.FormatInt(id, 10)
	}
	response, err := s.explorer().ExploreGroups(s.scopeContext(ctx), request)
	return s.labelGroups(ctx, response, err, participants)
}

func (s *scopedAnalyticalEngine) ExploreSelectionStats(ctx context.Context, request ExploreSelectionRequest) (*ExploreSelectionStats, error) {
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	return s.explorer().ExploreSelectionStats(s.scopeContext(ctx), request)
}

func (s *scopedAnalyticalEngine) ExploreFiles(ctx context.Context, request ExploreFilesRequest) (*ExploreFilesResponse, error) {
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	return s.explorer().ExploreFiles(s.scopeContext(ctx), request)
}

func (s *scopedAnalyticalEngine) ExploreMatchCounts(ctx context.Context, request ExploreMatchCountsRequest) (*ExploreMatchCountsResponse, error) {
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	return s.explorer().ExploreMatchCounts(s.scopeContext(ctx), request)
}

// cacheIdentity returns the ID that names a visible participant's identity
// inside the cache, and an ID that matches nothing for any other participant.
func (s *scopedAnalyticalEngine) cacheIdentity(ctx context.Context, id int64) (int64, error) {
	identities, err := s.identities(ctx, []int64{id})
	if err != nil {
		return 0, err
	}
	if identity := identities[id]; identity.Seen {
		return identity.CanonicalID, nil
	}
	return noVisibleParticipant, nil
}

// labelGroups adds the names that the caller may read to an answer whose keys
// are visible participants.
func (s *scopedAnalyticalEngine) labelGroups(
	ctx context.Context, response *ExploreGroupResponse, err error, participants bool,
) (*ExploreGroupResponse, error) {
	if err != nil || response == nil {
		return response, err
	}
	labels := map[string]*string{}
	var ids []int64
	collect := func(key string, label *string) {
		if id, err := strconv.ParseInt(key, 10, 64); err == nil {
			ids, labels[key] = append(ids, id), label
		}
	}
	rows, people := []ExploreGroupRow{}, []ExploreGroupCoParticipant{}
	if participants {
		rows = response.Rows
	}
	if response.Overview != nil {
		people = response.Overview.CoParticipants
	}
	for i := range rows {
		collect(rows[i].Key, &rows[i].Label)
	}
	for i := range people {
		collect(people[i].Key, &people[i].Label)
	}
	if len(ids) == 0 {
		return response, nil
	}
	named, err := s.peopleContext(ctx)
	if err != nil {
		return nil, err
	}
	identities, err := s.identities(named, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		*labels[strconv.FormatInt(id, 10)] = identities[id].Label
	}
	return response, nil
}

func (s *scopedAnalyticalEngine) people() PeopleAnalyzer {
	analyzer, _ := s.inner.(PeopleAnalyzer)
	return analyzer
}

func (s *scopedAnalyticalEngine) SearchPeople(ctx context.Context, request PersonSearchRequest) (*PersonSearchResponse, error) {
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	named, err := s.peopleContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.people().SearchPeople(named, request)
}

// GetPerson and GetPersonSummary read the participants that the caller names.
// The API passes the ones that the store admits.
func (s *scopedAnalyticalEngine) GetPerson(ctx context.Context, id int64, analyticalContext Context, clusterMemberIDs []int64) (*PersonSummary, error) {
	named, err := s.peopleContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.people().GetPerson(named, id, s.restrictContext(analyticalContext), clusterMemberIDs)
}

func (s *scopedAnalyticalEngine) GetPersonSummary(ctx context.Context, id int64, explore ExploreRequest, clusterMemberIDs []int64) (*PersonSearchResponse, error) {
	explore, err := s.restrictExplore(ctx, explore)
	if err != nil {
		return nil, err
	}
	named, err := s.peopleContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.people().GetPersonSummary(named, id, explore, clusterMemberIDs)
}

func (s *scopedAnalyticalEngine) SearchDomains(ctx context.Context, request DomainSearchRequest) (*DomainSearchResponse, error) {
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	return s.people().SearchDomains(s.scopeContext(ctx), request)
}

func (s *scopedAnalyticalEngine) GetDomain(ctx context.Context, domain string, analyticalContext Context) (*DomainSummary, error) {
	return s.people().GetDomain(s.scopeContext(ctx), domain, s.restrictContext(analyticalContext))
}

func (s *scopedAnalyticalEngine) GetDomainSummary(ctx context.Context, domain string, explore ExploreRequest) (*DomainSearchResponse, error) {
	explore, err := s.restrictExplore(ctx, explore)
	if err != nil {
		return nil, err
	}
	return s.people().GetDomainSummary(s.scopeContext(ctx), domain, explore)
}

// CompletePeople searches the names and addresses of the visible participants.
func (s *scopedAnalyticalEngine) CompletePeople(ctx context.Context, request PeopleCompletionRequest) (*PeopleCompletionResponse, error) {
	completer, ok := s.inner.(PeopleCompleter)
	if !ok {
		return nil, ErrNotImplemented
	}
	named, err := s.peopleContext(ctx)
	if err != nil {
		return nil, err
	}
	return completer.CompletePeople(named, request)
}

func (s *scopedAnalyticalEngine) ListPersonInboxes(ctx context.Context, request PersonInboxRequest) (*PersonInboxResponse, error) {
	analyzer, ok := s.inner.(PeopleInboxAnalyzer)
	if !ok {
		return nil, ErrNotImplemented
	}
	canonical, err := s.cacheIdentity(ctx, request.CanonicalID)
	if err != nil {
		return nil, err
	}
	request.CanonicalID = canonical
	response, err := analyzer.ListPersonInboxes(s.scopeContext(ctx), request)
	if err != nil || response == nil {
		return response, err
	}
	rows := make([]PersonInboxRow, 0, len(response.Rows))
	for _, row := range response.Rows {
		if s.sees(row.SourceID) {
			rows = append(rows, row)
		}
	}
	response.Rows = rows
	return response, nil
}

// ResolveCanonicalParticipant names an identity by its smallest visible
// participant. The reads that take the result accept any visible one. Any other
// participant stands for itself, as one without a link does.
func (s *scopedAnalyticalEngine) ResolveCanonicalParticipant(ctx context.Context, participantID int64) (int64, error) {
	if _, ok := s.inner.(RelationshipCanonicalResolver); !ok {
		return 0, ErrNotImplemented
	}
	identities, err := s.identities(ctx, []int64{participantID})
	if err != nil {
		return 0, err
	}
	if identity := identities[participantID]; identity.Seen {
		return identity.PersonID, nil
	}
	return participantID, nil
}

func (s *scopedAnalyticalEngine) relationships() RelationshipAnalyzer {
	analyzer, _ := s.inner.(RelationshipAnalyzer)
	return analyzer
}

func (s *scopedAnalyticalEngine) Relationships(ctx context.Context, request RelationshipsRequest) (*RelationshipsResponse, error) {
	explore, err := s.restrictExplore(ctx, ExploreRequest{Context: request.Context})
	if err != nil {
		return nil, err
	}
	request.Context = explore.Context
	named, err := s.peopleContext(ctx)
	if err != nil {
		return nil, err
	}
	return s.relationships().Relationships(named, request)
}

func (s *scopedAnalyticalEngine) RelationshipTimeline(ctx context.Context, request RelationshipTimelineRequest) (*RelationshipTimelineResponse, error) {
	explore, err := s.restrictExplore(ctx, ExploreRequest{Context: request.Context})
	if err != nil {
		return nil, err
	}
	request.Context = explore.Context
	request.CanonicalID, err = s.cacheIdentity(ctx, request.CanonicalID)
	if err != nil {
		return nil, err
	}
	return s.relationships().RelationshipTimeline(s.scopeContext(ctx), request)
}

// RelationshipCalendar adds up every message of an identity. The API answers
// only for one that the caller sees as a whole. The scope in the context makes
// the engine rank it among the people of the visible sources.
func (s *scopedAnalyticalEngine) RelationshipCalendar(ctx context.Context, request RelationshipCalendarRequest) (*RelationshipCalendarResponse, error) {
	analyzer, ok := s.inner.(RelationshipCalendarAnalyzer)
	if !ok {
		return nil, ErrNotImplemented
	}
	canonical, err := s.cacheIdentity(ctx, request.CanonicalID)
	if err != nil {
		return nil, err
	}
	request.CanonicalID = canonical
	return analyzer.RelationshipCalendar(s.scopeContext(ctx), request)
}

func (s *scopedAnalyticalEngine) SearchFiles(ctx context.Context, request FileSearchRequest) (*FileSearchResponse, error) {
	searcher, ok := s.inner.(FileSearcher)
	if !ok {
		return nil, ErrNotImplemented
	}
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	return searcher.SearchFiles(s.scopeContext(ctx), request)
}

func (s *scopedAnalyticalEngine) GroupFiles(ctx context.Context, request FileGroupRequest) (*ExploreGroupResponse, error) {
	grouper, ok := s.inner.(FileGrouper)
	if !ok {
		return nil, ErrNotImplemented
	}
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	response, err := grouper.GroupFiles(s.scopeContext(ctx), request)
	return s.labelGroups(ctx, response, err, request.Dimension == groupByParticipant)
}

// QuerySQL cannot be confined to a set of sources.
func (s *scopedAnalyticalEngine) QuerySQL(context.Context, string) (*QueryResult, error) {
	return nil, ErrScopedSQL
}

// scopedEmailWorkEngine preserves the optional native family-reader capability.
type scopedEmailWorkEngine struct{ *scopedAnalyticalEngine }

func (s *scopedEmailWorkEngine) EmailWorkMembers(ctx context.Context, request EmailWorkMembersRequest) (*EmailWorkMembersResponse, error) {
	request.Explore.Context.RowUnit = RowUnitEmailWork
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	reader, ok := s.inner.(EmailWorkExplorer)
	if !ok {
		return nil, &CacheUnavailableError{Readiness: CacheAbsent}
	}
	return reader.EmailWorkMembers(s.scopeContext(ctx), request)
}

// ReadOriginalMessage preserves the native export contract within this user's
// source authority, including ambiguity resolution before MIME is retrieved.
func (s *scopedEngine) ReadOriginalMessage(ctx context.Context, ref MessageRef, maxBytes int64) (*OriginalMessage, error) {
	return s.ReadOriginalMessageForSources(ctx, ref, maxBytes, nil)
}

func (s *scopedEngine) ReadOriginalMessageForSources(ctx context.Context, ref MessageRef, maxBytes int64, sourceIDs []int64) (*OriginalMessage, error) {
	reader, ok := s.inner.(SourceOriginalMessageReader)
	if !ok {
		return nil, ErrOriginalExportUnsupported
	}
	original, err := reader.ReadOriginalMessageForSources(s.scopeContext(ctx), ref, maxBytes, s.restrict(sourceIDs))
	if err != nil {
		return nil, err
	}
	if original == nil || !s.sees(original.SourceID) {
		return nil, store.ErrMessageNotFound
	}
	return original, nil
}

func (s *scopedEngine) ListThread(ctx context.Context, q ThreadQuery) (*ThreadPage, error) {
	reader, ok := s.inner.(OriginalMessageReader)
	if !ok {
		return nil, ErrOriginalExportUnsupported
	}
	q.SourceIDs = s.restrict(q.SourceIDs)
	return reader.ListThread(s.scopeContext(ctx), q)
}

func (s *scopedEngine) ListVirtualAccounts(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	lister, ok := s.inner.(VirtualAccountLister)
	if !ok {
		return map[int64][]store.VirtualAccount{}, nil
	}
	accounts, err := lister.ListVirtualAccounts(ctx)
	if err != nil {
		return nil, err
	}
	visible := make(map[int64][]store.VirtualAccount)
	for sourceID, entries := range accounts {
		if s.sees(sourceID) {
			visible[sourceID] = entries
		}
	}
	return visible, nil
}

func (s *scopedEngine) ResolveMessageID(ctx context.Context, ref string) (int64, string, error) {
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil && id > 0 {
		message, err := s.GetMessage(ctx, id)
		if err != nil {
			return 0, "", err
		}
		if message != nil {
			return message.ID, message.SourceMessageID, nil
		}
	}
	message, err := s.GetMessageBySourceID(ctx, ref, nil)
	if err != nil {
		return 0, "", err
	}
	if message == nil {
		return 0, "", store.ErrMessageNotFound
	}
	return message.ID, message.SourceMessageID, nil
}

// ExpandParticipantClusterMembers widens the visible participants to their
// linked ones, for a filter on messages. Every query that takes the result
// still intersects the source scope. Any other participant stays alone.
func (s *scopedAnalyticalEngine) ExpandParticipantClusterMembers(ctx context.Context, ids []int64) ([]int64, error) {
	expander, ok := s.inner.(interface {
		ExpandParticipantClusterMembers(ctx context.Context, ids []int64) ([]int64, error)
	})
	if !ok {
		return slices.Clone(ids), nil
	}
	identities, err := s.identities(ctx, ids)
	if err != nil {
		return nil, err
	}
	var seen, alone []int64
	for _, id := range ids {
		if identities[id].Seen {
			seen = append(seen, id)
		} else {
			alone = append(alone, id)
		}
	}
	if len(seen) > 0 {
		if seen, err = expander.ExpandParticipantClusterMembers(ctx, seen); err != nil {
			return nil, err
		}
	}
	members := slices.Concat(seen, alone)
	slices.Sort(members)
	return slices.Compact(members), nil
}

func (s *scopedAnalyticalEngine) ResolveExploreMeetings(ctx context.Context, request ExploreSelectionRequest, limit int) (*ExploreMeetingSelection, error) {
	resolver, ok := s.inner.(ExploreMeetingResolver)
	if !ok {
		return nil, fmt.Errorf("%w: meeting selection", errors.ErrUnsupported)
	}
	explore, err := s.restrictExplore(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	request.Explore = explore
	return resolver.ResolveExploreMeetings(s.scopeContext(ctx), request, limit)
}

// scopedLiveExploreEngine keeps the live entry listing for a scoped caller. The
// snapshot is the inner engine's; the listing and the emptiness check are
// confined to the visible sources.
type scopedLiveExploreEngine struct {
	*scopedTextEngine

	live LiveExplorer
}

func (s *scopedLiveExploreEngine) Explore(ctx context.Context, request ExploreRequest) (*ExploreResponse, error) {
	request.Context = s.restrictContext(request.Context) // The live listing has no participant filter.
	return s.live.Explore(ctx, request)
}

func (s *scopedLiveExploreEngine) BeginExploreSnapshot(ctx context.Context) (context.Context, func(), string, error) {
	return s.live.BeginExploreSnapshot(ctx)
}

func (s *scopedLiveExploreEngine) ArchiveEmpty(ctx context.Context) (bool, error) {
	return s.live.ArchiveEmpty(s.scopeContext(ctx))
}
