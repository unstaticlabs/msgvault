package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

// UserStore is the daemon's view of users: identity-provider sign-ins, the
// binding of principals to users, and the sources each user may read.
type UserStore interface {
	RecordUserLogin(ctx context.Context, login store.UserLogin) (*store.User, error)
	GetUser(ctx context.Context, id int64) (*store.User, error)
	GetUserByEmail(ctx context.Context, email string) (*store.User, error)
	GetUserByIdentity(ctx context.Context, issuer, subject string) (*store.User, error)
	ListUsers(ctx context.Context) ([]store.User, error)
	ListUserSourceIDs(ctx context.Context, userID int64) ([]int64, error)
	SetUserSources(ctx context.Context, userID int64, sourceIDs []int64) error
	SetUserDisabled(ctx context.Context, id int64, disabled bool) error
}

// visibilityTTL bounds how long a binding change (sources, disabled) takes
// to reach a live session or key.
const visibilityTTL = 30 * time.Second

var (
	errActingUserNotAllowed  = errors.New("this credential may not act on behalf of a user")
	errActingUserUnknown     = errors.New("acting user is not a known user")
	errActingIdentityInvalid = errors.New("acting identity assertion is invalid")
	errUserDisabled          = errors.New("user is disabled")
)

// actingUser is what a request asserts about the person it is made for: the
// address in authz.ActingUserHeader and, from a service that verified the
// person itself, the identity behind it.
type actingUser struct {
	email    string
	identity *authz.ActingIdentity
	// identityErr records an identity header the daemon cannot trust. The
	// request is refused rather than served with the caller's own view.
	identityErr error
}

func actingUserFromRequest(r *http.Request) actingUser {
	acting := actingUser{email: strings.TrimSpace(r.Header.Get(authz.ActingUserHeader))}
	if raw := r.Header.Get(authz.ActingIdentityHeader); raw != "" {
		identity, err := authz.ParseActingIdentity(raw)
		if err != nil {
			acting.identityErr = err
		} else {
			acting.identity = &identity
		}
	}
	return acting
}

type visibilityEntry struct {
	principal authz.Principal
	err       error
	expires   time.Time
}

type visibilityCache struct {
	mu      sync.Mutex
	entries map[string]visibilityEntry
	now     func() time.Time
}

func newVisibilityCache() *visibilityCache {
	return &visibilityCache{entries: make(map[string]visibilityEntry), now: time.Now}
}

func (c *visibilityCache) get(key string) (visibilityEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !c.now().Before(entry.expires) {
		delete(c.entries, key)
		return visibilityEntry{}, false
	}
	return entry, true
}

// reset drops every cached binding after an administrative change.
func (c *visibilityCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]visibilityEntry)
}

func (c *visibilityCache) put(key string, entry visibilityEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) > 1024 {
		c.entries = make(map[string]visibilityEntry)
	}
	entry.expires = c.now().Add(visibilityTTL)
	c.entries[key] = entry
}

// finishAuthentication completes a credential-derived principal: an acting
// user replaces the caller when the credential allows it, and every
// non-administrator is confined to the sources bound to their user. It fails
// closed: a resolution error, a disabled user, or a principal with no user
// leaves the caller unauthenticated or with no visible source.
func (s *Server) finishAuthentication(r *http.Request, auth requestAuthentication, allowActing bool) requestAuthentication {
	if auth.Mode == AuthModeRequired || auth.Mode == AuthModeLoopback {
		return auth
	}
	acting := actingUserFromRequest(r)
	principal, err := s.resolvePrincipal(r.Context(), auth.Principal, acting, allowActing)
	if err != nil {
		s.logger.Warn("principal resolution refused",
			"principal", string(auth.Principal.Kind)+":"+auth.Principal.Name,
			"acting_user", acting.email, "error", err)
		return requestAuthentication{Mode: AuthModeRequired}
	}
	auth.Principal = principal
	if auth.Mode == AuthModeAPIKey && acting.email != "" {
		// The credential is a service key; the request is the user's.
		auth.trustedForCLIDuration = principal.Role == authz.RoleAdmin
	}
	return auth
}

func (s *Server) resolvePrincipal(ctx context.Context, principal authz.Principal, acting actingUser, allowActing bool) (authz.Principal, error) {
	if acting.email != "" {
		if !allowActing {
			return authz.Principal{}, errActingUserNotAllowed
		}
		if acting.identityErr != nil {
			return authz.Principal{}, fmt.Errorf("%w: %w", errActingIdentityInvalid, acting.identityErr)
		}
		if s.userStore == nil {
			return authz.Principal{}, errActingUserUnknown
		}
		user, err := s.lookupActingUser(ctx, acting)
		if err != nil {
			return authz.Principal{}, err
		}
		if user.Disabled {
			return authz.Principal{}, errUserDisabled
		}
		role, err := authz.ParseRole(user.Role)
		if err != nil {
			role = authz.RoleViewer
		}
		name := user.DisplayName
		if name == "" {
			name = user.Email
		}
		principal = authz.Principal{Kind: authz.PrincipalUser, Name: name, Email: user.Email, Role: role, UserID: user.ID}
	}
	if principal.Role == authz.RoleAdmin {
		principal.VisibleSourceIDs = nil
		return principal, nil
	}
	key := cacheKey(principal)
	if entry, ok := s.visibility.get(key); ok {
		if entry.err != nil {
			return authz.Principal{}, entry.err
		}
		principal.UserID = entry.principal.UserID
		principal.VisibleSourceIDs = entry.principal.VisibleSourceIDs
		return principal, nil
	}
	resolved, err := s.lookupVisibility(ctx, principal)
	// A refusal lasts as long as its binding. Any other failure belongs to this
	// request alone, such as a caller that went away, and must not answer the next.
	if err == nil || errors.Is(err, errUserDisabled) {
		s.visibility.put(key, visibilityEntry{principal: resolved, err: err})
	}
	if err != nil {
		return authz.Principal{}, err
	}
	return resolved, nil
}

// lookupActingUser finds the user a trusted service acts for. When the
// service asserts the identity it verified, the daemon records it as a
// sign-in, as the browser login does: an unknown address becomes a user with
// the asserted role, and a role or display name the identity provider changed
// since is refreshed. Without the assertion only an existing user is accepted.
func (s *Server) lookupActingUser(ctx context.Context, acting actingUser) (*store.User, error) {
	user, err := s.userStore.GetUserByEmail(ctx, acting.email)
	switch {
	case errors.Is(err, store.ErrUserNotFound):
		if acting.identity == nil {
			return nil, errActingUserUnknown
		}
		user, err = s.recordActingLogin(ctx, acting, "")
		if err != nil {
			return nil, err
		}
		s.logger.Info("user created from a trusted service's identity assertion",
			"email", user.Email, "role", user.Role, "issuer", acting.identity.Issuer)
		return user, nil
	case err != nil:
		return nil, err
	case user.Disabled:
		// Refused by the caller; a disabled user's record is left as it is.
		return user, nil
	}
	if acting.identity != nil && actingIdentityChanged(user, *acting.identity) {
		return s.recordActingLogin(ctx, acting, user.DisplayName)
	}
	return user, nil
}

// actingIdentityChanged reports whether the asserted role or display name
// differs from the stored one; a provider that supplied no name keeps the
// stored name.
func actingIdentityChanged(user *store.User, identity authz.ActingIdentity) bool {
	return user.Role != string(identity.Role) || (identity.Name != "" && user.DisplayName != identity.Name)
}

func (s *Server) recordActingLogin(ctx context.Context, acting actingUser, currentName string) (*store.User, error) {
	name := acting.identity.Name
	if name == "" {
		name = currentName
	}
	user, err := s.userStore.RecordUserLogin(ctx, store.UserLogin{
		Issuer: acting.identity.Issuer, Subject: acting.identity.Subject, Email: acting.email,
		DisplayName: name, Role: string(acting.identity.Role),
	})
	if err != nil {
		// A concurrent first request may have created the user meanwhile.
		if existing, lookupErr := s.userStore.GetUserByEmail(ctx, acting.email); lookupErr == nil {
			return existing, nil
		}
		return nil, fmt.Errorf("record acting user login: %w", err)
	}
	return user, nil
}

func cacheKey(principal authz.Principal) string {
	return strings.Join([]string{string(principal.Kind), principal.Name, principal.Email,
		principal.IdentityIssuer, principal.IdentitySubject, string(principal.Role)}, "\x00")
}

// lookupVisibility finds the user behind a non-administrator principal and
// loads the sources bound to them. No user means no sources.
func (s *Server) lookupVisibility(ctx context.Context, principal authz.Principal) (authz.Principal, error) {
	principal.VisibleSourceIDs = []int64{}
	if s.userStore == nil {
		return principal, nil
	}
	var (
		user *store.User
		err  error
	)
	switch {
	case principal.UserID != 0:
		user, err = s.userStore.GetUser(ctx, principal.UserID)
	case principal.IdentityIssuer != "" && principal.IdentitySubject != "":
		user, err = s.userStore.GetUserByIdentity(ctx, principal.IdentityIssuer, principal.IdentitySubject)
		if errors.Is(err, store.ErrUserNotFound) && principal.Email != "" {
			user, err = s.userStore.GetUserByEmail(ctx, principal.Email)
		}
	case principal.Email != "":
		user, err = s.userStore.GetUserByEmail(ctx, principal.Email)
	default:
		return principal, nil
	}
	if errors.Is(err, store.ErrUserNotFound) {
		return principal, nil
	}
	if err != nil {
		return authz.Principal{}, err
	}
	if user.Disabled {
		return authz.Principal{}, errUserDisabled
	}
	principal.UserID = user.ID
	sources, err := s.userStore.ListUserSourceIDs(ctx, user.ID)
	if err != nil {
		return authz.Principal{}, err
	}
	principal.VisibleSourceIDs = sources
	return principal, nil
}

// principalFromContext returns the request principal recorded by the
// security middleware, or a zero principal outside a request.
func principalFromContext(ctx context.Context) authz.Principal {
	if security, ok := ctx.Value(requestSecurityContextKey{}).(requestSecurity); ok {
		return security.auth.Principal
	}
	return authz.Principal{}
}

// requestPrincipal returns the caller of r.
func (s *Server) requestPrincipal(r *http.Request) authz.Principal {
	return s.requestAuthentication(r).Principal
}

// scopeEngine confines an engine to the principal's sources.
// The archive store decides whose curated names the engine shows, and which
// visible transcripts record one meeting.
func (s *Server) scopeEngine(engine query.Engine, principal authz.Principal) query.Engine {
	if engine == nil || !principal.Scoped() {
		return engine
	}
	var people query.PeopleVisibility
	if reader, ok := s.store.(RecordVisibilityStore); ok {
		people = func(ctx context.Context, ids []int64) (map[int64]bool, error) {
			return reader.VisibleRecordsContext(ctx, store.ScopedPerson, ids)
		}
	}
	var meetings query.MeetingGrouper
	if grouper, ok := s.store.(MeetingGroupStore); ok {
		meetings = grouper.MeetingTranscriptGroupsAmongContext
	}
	return query.NewScopedEngineWithPeople(engine, principal.VisibleSourceIDs, people, meetings)
}

// writeScopeError maps the scoped engine's refusals to client errors.
func writeScopeError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, query.ErrScopeRequiresSource):
		writeError(w, http.StatusBadRequest, "scope_requires_source", err.Error())
		return true
	case errors.Is(err, query.ErrScopedSQL):
		writeError(w, http.StatusForbidden, "forbidden", err.Error())
		return true
	}
	return false
}

// requireVisibleMessage checks source authority before optional message adapters
// read provider tags, recordings, or any other message-specific content.
func (s *Server) requireVisibleMessage(w http.ResponseWriter, r *http.Request, id int64) bool {
	if !s.requestPrincipal(r).Scoped() {
		return true
	}
	engine := s.queryEngineForContext(r.Context())
	if engine == nil {
		writeError(w, http.StatusServiceUnavailable, "scope_unavailable", "Scoped access needs the analytics engine")
		return false
	}
	message, err := engine.GetMessage(r.Context(), id)
	if err != nil {
		if !s.writeIfContextError(w, err) {
			writeError(w, http.StatusServiceUnavailable, "scope_unavailable", "Message visibility could not be checked")
		}
		return false
	}
	if message == nil {
		writeError(w, http.StatusNotFound, "not_found", "Message not found")
		return false
	}
	return true
}

// visibleSources intersects an explicit request with the authenticated user's
// sources. The impossible ID keeps an empty scope from becoming an all-source query.
func visibleSources(ctx context.Context, requested []int64) []int64 {
	principal := principalFromContext(ctx)
	if !principal.Scoped() {
		return requested
	}
	permitted := make(map[int64]bool, len(principal.VisibleSourceIDs))
	for _, id := range principal.VisibleSourceIDs {
		permitted[id] = true
	}
	ids := principal.VisibleSourceIDs
	if requested != nil {
		ids = requested
	}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if permitted[id] {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return []int64{-1}
	}
	return out
}

// principalSourceScope installs the principal's visible sources as the
// request's source scope, the one every store and engine read honors. A user's
// sources reach the readers through this single boundary instead of each
// handler remembering to pass them on. An administrator or an unbound caller
// carries none; an empty binding stays an empty set, which reads as nothing
// visible, never as everything.
func principalSourceScope(ctx context.Context, principal authz.Principal) context.Context {
	if !principal.Scoped() {
		return ctx
	}
	return sourcescope.WithSourceIDs(ctx, principal.VisibleSourceIDs)
}

// scheduleVisibility reports whether the principal sees some, and whether it
// sees all, of the sources a scheduled account label syncs.
func (s *Server) scheduleVisibility(ctx context.Context, principal authz.Principal, label string) (some, all bool, err error) {
	if !principal.Scoped() {
		return true, true, nil
	}
	// The lookup resolves every source behind the label; the request's source
	// scope would hide the ones the answer is about.
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return false, false, fmt.Errorf("resolve scheduled account: %w", apiErr)
	}
	matches, err := bindCLIStoreContext(sourcescope.WithoutSourceIDs(ctx), cliStore).GetSourcesByIdentifierOrDisplayName(label)
	if err != nil {
		return false, false, fmt.Errorf("resolve scheduled account: %w", err)
	}
	matches, _ = scheduler.SelectSyncSources(matches, label)
	all = len(matches) > 0
	for _, match := range matches {
		sees := principal.Sees(match.ID)
		some = some || sees
		all = all && sees
	}
	return some, all, nil
}

// visibleSchedules keeps the account schedules that sync a source the
// principal sees. The last error is dropped when the schedule also syncs a
// hidden source, because its text may describe that one.
func (s *Server) visibleSchedules(ctx context.Context, principal authz.Principal, statuses []AccountStatus) ([]AccountStatus, error) {
	visible := make([]AccountStatus, 0, len(statuses))
	for _, status := range statuses {
		some, all, err := s.scheduleVisibility(ctx, principal, status.Email)
		if err != nil {
			return nil, err
		}
		if !some {
			continue
		}
		if !all {
			status.LastError = ""
		}
		visible = append(visible, status)
	}
	return visible, nil
}

// hostSourceScoped reports a source scope installed by an embedding host, as
// opposed to the one derived from a user's own visible sources.
func hostSourceScoped(ctx context.Context) bool {
	return sourcescope.Restricted(ctx) && !principalFromContext(ctx).Scoped()
}

// scopedStoreReadContext carries the same source boundary used by the query
// engine into native Store readers. An empty binding remains an empty set.
func scopedStoreReadContext(ctx context.Context) context.Context {
	principal := principalFromContext(ctx)
	if principal.Scoped() {
		return sourcescope.WithSourceIDs(ctx, principal.VisibleSourceIDs)
	}
	return ctx
}
