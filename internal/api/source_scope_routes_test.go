package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
)

const (
	routeScopeAdmin   = "route-admin-key"
	routeScopeLimited = "route-limited-key"
	routeScopeMember  = "route-member-key"
	routeScopeEmpty   = "route-empty-key"
	// routeScopeOther sees only the source "unseen".
	routeScopeOther = "route-other-key"

	routeSeenAccount   = "seen@example.test"
	routeUnseenAccount = "unseen@example.test"
)

// Every value that only the source "seen" or only "unseen" holds carries the
// matching marker, so an answer that leaks one is caught whatever its shape.
var (
	routeSeenMarkers   = []string{routeSeenAccount, "SEENFILE", "SEENCOLL", "SEENERR", "SEENMANIFEST"}
	routeUnseenMarkers = []string{routeUnseenAccount, "UNSEENFILE", "UNSEENCOLL", "UNSEENERR", "UNSEENMANIFEST", "UNSEENIDENT", "UNSEENBYTES"}
)

type routeScopeStore struct {
	*store.Store

	manifests *deletion.Manager
}

func (s routeScopeStore) ListDeletionManifests(context.Context, deletion.Status) ([]*deletion.Manifest, error) {
	return s.manifests.ListByStatus(deletion.StatusPending)
}

func (s routeScopeStore) GetDeletionManifest(_ context.Context, id string) (*deletion.Manifest, deletion.Status, error) {
	return s.manifests.GetManifestWithStatus(id)
}

func (s routeScopeStore) CancelDeletionManifest(context.Context, string) error { return nil }

type routeScopeSource struct {
	id, message, file int64
	hash, manifest    string
	job               string
}

type routeScopeFixture struct {
	srv          *Server
	st           *store.Store
	seen, unseen routeScopeSource
	shared       string
}

func newRouteScopeFixture(t *testing.T) routeScopeFixture {
	t.Helper()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	home := t.TempDir()
	cfg := &config.Config{
		HomeDir: home, Data: config.DataConfig{DataDir: home},
		Server: config.ServerConfig{APIKey: routeScopeAdmin},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "limited", Key: routeScopeLimited, Role: "viewer", User: "limited@users.example.test"},
			{Name: "member", Key: routeScopeMember, Role: "member", User: "limited@users.example.test"},
			{Name: "empty", Key: routeScopeEmpty, Role: "viewer", User: "empty@users.example.test"},
			{Name: "other", Key: routeScopeOther, Role: "viewer", User: "other@users.example.test"},
		}},
		Accounts: []config.AccountSchedule{
			{Email: routeSeenAccount, Schedule: "0 1 * * *", Enabled: true},
			{Email: routeUnseenAccount, Schedule: "0 2 * * *", Enabled: true},
		},
	}
	manifests, err := deletion.NewManager(filepath.Join(home, "deletions"))
	require.NoError(err)

	blob := func(content string) string {
		sum := sha256.Sum256([]byte(content))
		hash := hex.EncodeToString(sum[:])
		require.NoError(os.MkdirAll(filepath.Join(cfg.AttachmentsDir(), hash[:2]), 0o700))
		require.NoError(os.WriteFile(filepath.Join(cfg.AttachmentsDir(), hash[:2], hash), []byte(content), 0o600))
		return hash
	}
	shared := blob("bytes held by both sources")
	seed := func(account, marker string) routeScopeSource {
		source, err := st.GetOrCreateSource("gmail", account)
		require.NoError(err)
		conversation, err := st.EnsureConversation(t.Context(), source.ID, marker+"-thread", "Synthetic")
		require.NoError(err)
		message, err := st.UpsertMessageContext(t.Context(), &store.Message{
			SourceID: source.ID, ConversationID: conversation, SourceMessageID: marker + "-m1", MessageType: "email",
		})
		require.NoError(err)
		hash := blob(marker + "BYTES")
		require.NoError(st.UpsertAttachment(t.Context(), message, marker+"FILE.txt", "text/plain", hash[:2]+"/"+hash, hash, 9))
		var file int64
		require.NoError(st.DB().QueryRowContext(t.Context(),
			st.Rebind(`SELECT id FROM attachments WHERE message_id = ?`), message).Scan(&file))
		require.NoError(st.UpsertAttachment(t.Context(), message, marker+"FILE-shared.txt", "text/plain", shared[:2]+"/"+shared, shared, 9))
		require.NoError(st.AddAccountIdentity(source.ID, marker+"IDENT@example.test", "manual"))
		_, err = st.CreateCollection(marker+"COLL", "", []int64{source.ID})
		require.NoError(err)
		job := marker + "-job"
		_, err = st.CreateSyncOperation(source.ID, job)
		require.NoError(err)
		manifest := deletion.NewManifestForSource(marker+"MANIFEST", []string{marker + "-m1"},
			deletion.SourceReference{ID: source.ID, Type: "gmail", Identifier: account})
		manifest.Filters.Account = account
		require.NoError(manifests.SaveManifest(manifest))
		return routeScopeSource{id: source.ID, message: message, file: file, hash: hash, manifest: manifest.ID, job: job}
	}
	seen := seed(routeSeenAccount, "SEEN")
	unseen := seed(routeUnseenAccount, "UNSEEN")

	for email, sources := range map[string][]int64{
		"limited@users.example.test": {seen.id},
		"empty@users.example.test":   {},
		"other@users.example.test":   {unseen.id},
	} {
		user, err := st.RecordUserLogin(t.Context(), store.UserLogin{
			Issuer: "https://idp.example.test", Subject: email, Email: email, DisplayName: email, Role: "viewer",
		})
		require.NoError(err)
		require.NoError(st.SetUserSources(t.Context(), user.ID, sources))
	}

	scheduled := newMockScheduler()
	scheduled.statuses = []AccountStatus{
		{Email: routeSeenAccount, Schedule: "0 1 * * *", LastError: "SEENERR", LastRun: time.Now()},
		{Email: routeUnseenAccount, Schedule: "0 2 * * *", LastError: "UNSEENERR"},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg, Store: routeScopeStore{Store: st, manifests: manifests}, UserStore: st, Scheduler: scheduled,
		Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger(),
	})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return routeScopeFixture{srv: srv, st: st, seen: seen, unseen: unseen, shared: shared}
}

func (f routeScopeFixture) get(t *testing.T, key, path string) (int, string) {
	t.Helper()
	response := performSessionRequest(t, f.srv, http.MethodGet, path, nil, withKey(key), false)
	return response.Code, response.Body.String()
}

func TestLimitedUsersNeverReadOtherSources(t *testing.T) {
	f := newRouteScopeFixture(t)
	id := func(value int64) string { return strconv.FormatInt(value, 10) }

	// limited and empty are the statuses expected for the user bound to one
	// source and for the user bound to none; administrators always get 200.
	routes := []struct {
		name, path     string
		limited, empty int
	}{
		{"file seen", "/api/v1/files/" + id(f.seen.file), 200, 404},
		{"file unseen", "/api/v1/files/" + id(f.unseen.file), 404, 404},
		{"file content seen", "/api/v1/files/" + id(f.seen.file) + "/content", 200, 404},
		{"file content unseen", "/api/v1/files/" + id(f.unseen.file) + "/content", 404, 404},
		{"cli attachment seen", "/api/v1/cli/attachment?content_hash=" + f.seen.hash, 200, 404},
		{"cli attachment unseen", "/api/v1/cli/attachment?content_hash=" + f.unseen.hash, 404, 404},
		{"cli attachment shared", "/api/v1/cli/attachment?content_hash=" + f.shared, 200, 404},
		{"accounts", "/api/v1/accounts", 200, 200},
		{"scheduler status", "/api/v1/scheduler/status", 200, 200},
		{"source status", "/api/v1/sources/status", 200, 200},
		{"identities seen", "/api/v1/sources/" + id(f.seen.id) + "/identities", 200, 404},
		{"identities unseen", "/api/v1/sources/" + id(f.unseen.id) + "/identities", 404, 404},
		{"cli identities seen", "/api/v1/cli/identities?source_id=" + id(f.seen.id), 200, 400},
		{"cli identities unseen", "/api/v1/cli/identities?source_id=" + id(f.unseen.id), 400, 400},
		{"cli identities", "/api/v1/cli/identities", 200, 200},
		{"cli collections", "/api/v1/cli/collections", 200, 200},
		{"cli accounts", "/api/v1/cli/accounts", 200, 200},
		{"stats", "/api/v1/stats", 200, 200},
		{"cli stats", "/api/v1/cli/stats", 200, 200},
		{"deletions", "/api/v1/deletions", 200, 200},
		{"deletion seen", "/api/v1/deletions/" + f.seen.manifest, 200, 404},
		{"deletion unseen", "/api/v1/deletions/" + f.unseen.manifest, 404, 404},
		{"import job seen", "/api/v1/imports/" + f.seen.job, 200, 404},
		{"import job unseen", "/api/v1/imports/" + f.unseen.job, 404, 404},
	}
	// A not-found answer repeats the manifest ID it was asked for.
	echoes := strings.NewReplacer(f.seen.manifest, "", f.unseen.manifest, "")

	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			assert := assert.New(t)
			status, body := f.get(t, routeScopeAdmin, route.path)
			assert.Equal(200, status, "administrator: %s", body)

			status, body = f.get(t, routeScopeLimited, route.path)
			assert.Equal(route.limited, status, "limited user: %s", body)
			if status != 200 {
				body = echoes.Replace(body)
			}
			for _, marker := range routeUnseenMarkers {
				assert.NotContains(body, marker, "limited user")
			}

			status, body = f.get(t, routeScopeEmpty, route.path)
			assert.Equal(route.empty, status, "user without a source: %s", body)
			if status != 200 {
				body = echoes.Replace(body)
			}
			for _, marker := range slices.Concat(routeSeenMarkers, routeUnseenMarkers) {
				assert.NotContains(body, marker, "user without a source")
			}
		})
	}
}

func TestSourceScopeListsStayCompleteForWhoMaySee(t *testing.T) {
	assert := assert.New(t)
	f := newRouteScopeFixture(t)
	for path, markers := range map[string][2]string{
		"/api/v1/accounts":         {routeSeenAccount, routeUnseenAccount},
		"/api/v1/scheduler/status": {"SEENERR", "UNSEENERR"},
		"/api/v1/cli/collections":  {"SEENCOLL", "UNSEENCOLL"},
		"/api/v1/deletions":        {"SEENMANIFEST", "UNSEENMANIFEST"},
	} {
		_, body := f.get(t, routeScopeLimited, path)
		assert.Contains(body, markers[0], "limited user keeps their own data: %s", path)
		_, body = f.get(t, routeScopeAdmin, path)
		assert.Contains(body, markers[0], "administrator: %s", path)
		assert.Contains(body, markers[1], "administrator: %s", path)
	}
}

func TestHiddenSourceReadsLikeAMissingOne(t *testing.T) {
	assert := assert.New(t)
	f := newRouteScopeFixture(t)
	for _, route := range []string{"/api/v1/sources/%/identities", "/api/v1/cli/identities?source_id=%"} {
		hidden := strconv.FormatInt(f.unseen.id, 10)
		hiddenStatus, hiddenBody := f.get(t, routeScopeLimited, strings.Replace(route, "%", hidden, 1))
		missingStatus, missingBody := f.get(t, routeScopeLimited, strings.Replace(route, "%", "987", 1))
		assert.Equal(missingStatus, hiddenStatus, route)
		assert.Equal(missingBody, strings.ReplaceAll(hiddenBody, "source "+hidden, "source 987"), route)
	}
}

func TestStatsCoverOnlyVisibleSources(t *testing.T) {
	f := newRouteScopeFixture(t)
	for _, path := range []string{"/api/v1/stats", "/api/v1/cli/stats"} {
		for key, want := range map[string]int64{routeScopeAdmin: 2, routeScopeLimited: 1, routeScopeEmpty: 0} {
			assert := assert.New(t)
			response := performSessionRequest(t, f.srv, http.MethodGet, path, nil, withKey(key), false)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var body struct {
				StatsResponse

				Stats *StatsResponse `json:"stats"`
			}
			require.NoError(t, decodeJSONBody(response, &body))
			stats := body.StatsResponse
			if body.Stats != nil {
				stats = *body.Stats
			}
			assert.Equal(want, stats.TotalMessages, "%s %s messages", path, key)
			assert.Equal(want, stats.TotalAccounts, "%s %s accounts", path, key)
			assert.Equal(want*2, stats.TotalAttach, "%s %s attachments", path, key)
			assert.Equal(key == routeScopeAdmin, stats.DatabaseSize != nil,
				"%s %s: the database size covers every source", path, key)
		}
	}
}

func TestScheduleErrorOfAHiddenSourceStaysHidden(t *testing.T) {
	assert := assert.New(t)
	f := newRouteScopeFixture(t)
	// The same scheduled account now also syncs a source nobody bound.
	_, err := f.st.GetOrCreateSource("teams", routeSeenAccount)
	require.NoError(t, err)

	for _, path := range []string{"/api/v1/scheduler/status", "/api/v1/sources/status"} {
		status, body := f.get(t, routeScopeLimited, path)
		assert.Equal(http.StatusOK, status, path)
		assert.Contains(body, routeSeenAccount, "the schedule itself stays listed: %s", path)
		assert.NotContains(body, "SEENERR", "its error may describe the hidden source: %s", path)
		_, body = f.get(t, routeScopeAdmin, path)
		assert.Contains(body, "SEENERR", "administrator: %s", path)
	}
}

// cancelingScheduleStore cancels the request during the lookup that spans
// every source of a schedule, and records whether the lookup noticed.
type cancelingScheduleStore struct {
	routeScopeStore

	cancel  context.CancelFunc
	lookups int
}

func (s *cancelingScheduleStore) GetSourcesByIdentifierOrDisplayNameContext(ctx context.Context, label string) ([]*store.Source, error) {
	if !sourcescope.Restricted(ctx) {
		s.lookups++
		s.cancel()
	}
	return s.routeScopeStore.GetSourcesByIdentifierOrDisplayNameContext(ctx, label)
}

func TestScheduledSourceLookupStopsWithTheRequest(t *testing.T) {
	for _, path := range []string{"/api/v1/accounts", "/api/v1/scheduler/status", "/api/v1/sources/status"} {
		t.Run(path, func(t *testing.T) {
			assert := assert.New(t)
			f := newRouteScopeFixture(t)
			backend, ok := f.srv.store.(routeScopeStore)
			require.True(t, ok)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			lookup := &cancelingScheduleStore{routeScopeStore: backend, cancel: cancel}
			f.srv.store = lookup

			request := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			request.Header = withKey(routeScopeLimited)
			response := httptest.NewRecorder()
			f.srv.Router().ServeHTTP(response, request)

			assert.Equal(1, lookup.lookups, "the first canceled lookup ends the request")
			assert.NotContains(response.Body.String(), routeSeenAccount)
			assert.Equal(http.StatusServiceUnavailable, response.Code, "a canceled request is not a server fault")
		})
	}
}

func TestCachedInlinePartStaysScoped(t *testing.T) {
	assert := assert.New(t)
	f := newRouteScopeFixture(t)
	require.NoError(t, f.st.UpsertMessageRaw(f.unseen.message, []byte(strings.ReplaceAll(`MIME-Version: 1.0
Content-Type: multipart/related; boundary=b

--b
Content-Type: text/html

<img src="cid:logo@example.test">
--b
Content-Type: image/png
Content-ID: <logo@example.test>
Content-Disposition: inline

UNSEENBYTES
--b--
`, "\n", "\r\n"))))
	path := "/api/v1/messages/" + strconv.FormatInt(f.unseen.message, 10) + "/inline?cid=logo@example.test"

	status, body := f.get(t, routeScopeAdmin, path)
	require.Equal(t, http.StatusOK, status, body)
	status, body = f.get(t, routeScopeLimited, path)
	assert.Equal(http.StatusNotFound, status, "a part an administrator loaded is not served to others")
	assert.NotContains(body, "UNSEENBYTES")
}

// scopedCountEngine answers Explore counts from the sources it is asked about,
// so a count cached for one caller and served to another is visible.
type scopedCountEngine struct {
	coverageScanEngine
}

func countedSources(ctx query.Context) int64 {
	if slices.Equal(ctx.SourceIDs, []int64{-1}) {
		return 0
	}
	return 5
}

func (e *scopedCountEngine) ExploreCoverage(
	_ context.Context, request query.ExploreCoverageRequest, _ func([]int64) error,
) (*query.ExploreCoverageResult, error) {
	return &query.ExploreCoverageResult{CacheRevision: e.revision, EligibleCount: countedSources(request.Context)}, nil
}

func (e *scopedCountEngine) ExploreMatchCounts(
	_ context.Context, request query.ExploreMatchCountsRequest,
) (*query.ExploreMatchCountsResponse, error) {
	return &query.ExploreMatchCountsResponse{
		CacheRevision: e.revision,
		Counts:        map[string]int64{request.RowKeys[0]: countedSources(request.Explore.Context)},
	}, nil
}

func TestCachedExploreCountsStayWithTheirSources(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	user, err := st.RecordUserLogin(t.Context(), store.UserLogin{
		Issuer: "https://idp.example.test", Subject: "empty", Email: "empty@users.example.test", Role: "viewer",
	})
	require.NoError(t, err)
	require.NoError(t, st.SetUserSources(t.Context(), user.ID, nil))
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{
			Server: config.ServerConfig{APIKey: routeScopeAdmin},
			Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
				{Name: "empty", Key: routeScopeEmpty, Role: "viewer", User: "empty@users.example.test"},
				{Name: "other", Key: routeScopeOther, Role: "viewer", User: "other@users.example.test"},
			}},
		},
		Store: &mockStore{stats: &StoreStats{}}, UserStore: st,
		Engine:       &scopedCountEngine{coverageScanEngine{revision: "cache:one"}},
		Backend:      &filteredCoverageBackend{active: vector.Generation{ID: 7, State: vector.GenerationActive}},
		VectorStatus: VectorStatusReady, Logger: testLogger(),
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })

	for path, body := range map[string]string{
		"/api/v1/search/coverage":      `{}`,
		"/api/v1/explore/match-counts": `{"predicate":{"query":"alpha","search_mode":"full_text"},"row_keys":["source:1:message:m1"]}`,
	} {
		ask := func(key string) string {
			response := performSessionRequest(t, srv, http.MethodPost, path, []byte(body), withKey(key), false)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			return response.Body.String()
		}
		assert.Contains(ask(routeScopeAdmin), ":5", "administrator: %s", path)
		assert.NotContains(ask(routeScopeEmpty), ":5", "a user without a source must not get the cached count: %s", path)
	}
}
