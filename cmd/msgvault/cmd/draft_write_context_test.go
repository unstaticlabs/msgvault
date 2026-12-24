package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	emersionimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"golang.org/x/oauth2"
)

// providerHold stops the provider at the first write after arm, once the write
// is stored and before the answer, which is when a disconnect loses the
// response.
type providerHold struct {
	armed   atomic.Bool
	stored  chan struct{}
	release chan struct{}
}

func newProviderHold() *providerHold {
	return &providerHold{stored: make(chan struct{}), release: make(chan struct{})}
}

func (h *providerHold) wait() {
	if h.armed.CompareAndSwap(true, false) {
		close(h.stored)
		<-h.release
	}
}

type heldIMAPSession struct {
	imapserver.Session

	onAppend, onStore *providerHold
}

func (s *heldIMAPSession) Append(
	mailbox string, literal emersionimap.LiteralReader, options *emersionimap.AppendOptions,
) (*emersionimap.AppendData, error) {
	data, err := s.Session.Append(mailbox, literal, options)
	if err != nil {
		return nil, fmt.Errorf("append: %w", err)
	}
	if s.onAppend != nil {
		s.onAppend.wait()
	}
	return data, nil
}

func (s *heldIMAPSession) Store(
	w *imapserver.FetchWriter, set emersionimap.NumSet, flags *emersionimap.StoreFlags, options *emersionimap.StoreOptions,
) error {
	if err := s.Session.Store(w, set, flags, options); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if s.onStore != nil {
		s.onStore.wait()
	}
	return nil
}

// draftDaemon serves the adapter's CLI route the way the daemon does.
type draftDaemon struct {
	server *api.Server
	gate   *api.SerialOperationGate
	url    string
	// ended receives each request whose context ended, by a disconnect or by
	// the end of its handler.
	ended chan struct{}
}

func startDraftDaemon(t *testing.T, adapter *storeAPIAdapter, st *store.Store) draftDaemon {
	t.Helper()
	gate := api.NewSerialOperationGate()
	server := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{
			HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()},
			Server: config.ServerConfig{APIKey: "server-key-value"},
		},
		Store: adapter, UserStore: st, OperationGate: gate, Logger: slog.New(slog.DiscardHandler),
	})
	ended := make(chan struct{}, 16)
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		context.AfterFunc(r.Context(), func() { ended <- struct{}{} })
		server.Router().ServeHTTP(w, r)
	}))
	t.Cleanup(listener.Close)
	t.Cleanup(func() { _ = server.Shutdown(context.WithoutCancel(t.Context())) })
	return draftDaemon{server: server, gate: gate, url: listener.URL, ended: ended}
}

func (d draftDaemon) run(ctx context.Context, args ...string) (string, error) {
	body, err := json.Marshal(map[string]any{"args": args})
	if err != nil {
		return "", fmt.Errorf("encode request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url+"/api/v1/cli/run", strings.NewReader(string(body)))
	if err != nil {
		return "", fmt.Errorf("build request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer server-key-value")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", fmt.Errorf("send request: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	output, err := io.ReadAll(response.Body)
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}
	return string(output), nil
}

// disconnectDuringWrite sends the command and drops the connection while the
// provider holds the stored write. The daemon notices the disconnect before
// the provider answers.
func (d draftDaemon) disconnectDuringWrite(t *testing.T, hold *providerHold, args ...string) {
	t.Helper()
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	hold.armed.Store(true)
	result := make(chan error, 1)
	go func() {
		_, err := d.run(ctx, args...)
		result <- err
	}()
	select {
	case <-hold.stored:
	case err := <-result:
		require.FailNow(t, "the command ended before the provider write", "%v", err)
	}
	disconnect()
	require.ErrorIs(t, <-result, context.Canceled)
	<-d.ended
}

func (d draftDaemon) waitIdle(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	require.NoError(t, d.gate.Wait(ctx))
}

func newHeldIMAPFixture(t *testing.T, session heldIMAPSession) (draftReplyFixture, string) {
	t.Helper()
	addr, _ := startReviewCustomIMAPServer(t, func(inner imapserver.Session) imapserver.Session {
		return &heldIMAPSession{Session: inner, onAppend: session.onAppend, onStore: session.onStore}
	})
	return newReviewDraftReplyFixtureAtAddr(t, addr), addr
}

// A caller that disconnects while IMAP answers the APPEND loses the response.
// The daemon still records the draft, so a retry creates no second one.
func TestDraftReplyDisconnectDuringIMAPWriteKeepsOneDraft(t *testing.T) {
	assert := assert.New(t)
	hold := newProviderHold()
	fixture, addr := newHeldIMAPFixture(t, heldIMAPSession{onAppend: hold})
	daemon := startDraftDaemon(t, fixture.grantedAdapter(), fixture.store)
	reply := []string{
		api.CLIRunDraftReplyCommand, strconv.FormatInt(fixture.parentID, 10),
		"--from", testutil.IMAPTestUsername, "--body", "one reply", "--json",
	}
	keyed := slices.Concat(reply, []string{"--idempotency-key", "reply-1"})

	daemon.disconnectDuringWrite(t, hold, keyed...)
	close(hold.release)
	daemon.waitIdle(t)

	output, err := daemon.run(t.Context(), keyed...)
	require.NoError(t, err)
	assert.Contains(output, `\"status\":\"replayed\"`)
	output, err = daemon.run(t.Context(), reply...)
	require.NoError(t, err)
	assert.Contains(output, `\"status\":\"draft_exists\"`)
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, addr))
}

type gmailTestTransport struct{ host string }

func (g gmailTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.URL.Scheme, request.URL.Host = "http", g.host
	return http.DefaultTransport.RoundTrip(request)
}

// The same disconnect against the real Gmail client.
func TestDraftReplyDisconnectDuringGmailWriteKeepsOneDraft(t *testing.T) {
	assert := assert.New(t)
	hold := newProviderHold()
	var created atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendAs") {
			_, _ = io.WriteString(w, `{"sendAs":[{"sendAsEmail":"owner@example.test","isPrimary":true,"verificationStatus":"accepted"}]}`)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		number := created.Add(1)
		hold.wait()
		_, _ = fmt.Fprintf(w, `{"id":"draft-%d","message":{"id":"message-%d","threadId":"gmail-thread-1"}}`, number, number)
	}))
	t.Cleanup(provider.Close)
	target, err := url.Parse(provider.URL)
	require.NoError(t, err)
	fixture := newGmailDraftTestFixture(t)
	fixture.adapter.gmailDraftClientFactory = func(context.Context, *store.Source) (gmail.DraftAPI, error) {
		return gmail.NewClient(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test"}),
			gmail.WithHTTPClient(&http.Client{Transport: gmailTestTransport{host: target.Host}})), nil
	}
	daemon := startDraftDaemon(t, fixture.adapter, fixture.store)
	keyed := []string{
		api.CLIRunDraftReplyCommand, strconv.FormatInt(fixture.parentID, 10),
		"--from", fixture.source.Identifier, "--body", "one reply", "--json", "--idempotency-key", "reply-1",
	}

	daemon.disconnectDuringWrite(t, hold, keyed...)
	close(hold.release)
	daemon.waitIdle(t)

	output, err := daemon.run(t.Context(), keyed...)
	require.NoError(t, err)
	assert.Contains(output, `\"status\":\"replayed\"`)
	assert.Equal(int32(1), created.Load(), "drafts created in Gmail")
}

// drainWaitSignal receives a value when shutdown starts to wait for the gate.
type drainWaitSignal chan struct{}

func (s drainWaitSignal) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "Waiting for active archive operations") {
		s <- struct{}{}
	}
	return len(p), nil
}

// Shutdown waits for a write whose caller is gone, so the draft is recorded
// before the daemon closes the store.
func TestDaemonShutdownWaitsForADisconnectedDraftWrite(t *testing.T) {
	hold := newProviderHold()
	fixture, _ := newHeldIMAPFixture(t, heldIMAPSession{onAppend: hold})
	daemon := startDraftDaemon(t, fixture.grantedAdapter(), fixture.store)
	daemon.disconnectDuringWrite(t, hold, api.CLIRunDraftReplyCommand, strconv.FormatInt(fixture.parentID, 10),
		"--from", testutil.IMAPTestUsername, "--body", "one reply", "--json")

	stopped := make(chan error, 1)
	waiting := make(drainWaitSignal, 1)
	go func() {
		stopped <- shutdownServeRuntime(context.WithoutCancel(t.Context()), waiting, daemon.server, nil, daemon.gate, false)
	}()
	<-waiting
	_, _, held := daemon.gate.Holder()
	require.True(t, held, "the write still holds the gate that shutdown waits for")
	assert.Zero(t, liveManagedDraftCount(t, fixture.store, "imap_drafts", fixture.source.ID))
	close(hold.release)
	require.NoError(t, <-stopped)
	assert.Equal(t, 1, liveManagedDraftCount(t, fixture.store, "imap_drafts", fixture.source.ID))
}

func TestDraftWriteContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		caller, disconnect := context.WithCancel(t.Context())
		defer disconnect()
		ctx, cancel := draftWriteContext(caller)
		defer cancel()
		time.Sleep(3 * draftWriteGrace)
		require.NoError(t, ctx.Err(), "a connected caller has no limit")
		disconnect()
		time.Sleep(draftWriteGrace - time.Second)
		require.NoError(t, ctx.Err(), "the write outlives its caller")
		time.Sleep(time.Second)
		synctest.Wait()
		require.ErrorIs(t, ctx.Err(), context.Canceled)

		late, cancelLate := draftWriteContext(caller)
		defer cancelLate()
		require.ErrorIs(t, late.Err(), context.Canceled, "a caller that left starts no write")
	})
}

// A provider that never answers cannot hold the source after the caller left.
func TestDraftWriteEndsAfterTheGraceAndFreesTheSource(t *testing.T) {
	previous := draftWriteGrace
	draftWriteGrace = 100 * time.Millisecond
	t.Cleanup(func() { draftWriteGrace = previous })
	hold := newProviderHold()
	defer close(hold.release)
	fixture, _ := newHeldIMAPFixture(t, heldIMAPSession{onAppend: hold})
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	hold.armed.Store(true)
	result := make(chan error, 1)
	go func() {
		_, err := replyDraftRequest(ctx, fixture.grantedAdapter(), fixture.parentID,
			"--from", testutil.IMAPTestUsername, "--body", "one reply", "--json")
		result <- err
	}()
	<-hold.stored
	disconnect()
	require.EqualError(t, <-result, "remote_unknown")
	execution, err := fixture.store.AcquireSyncExecutionContext(t.Context(), fixture.source.ID)
	require.NoError(t, err)
	require.NoError(t, execution.Release())
}

// An edit or delete that loses its caller during the provider write stays
// recoverable: msgvault knows the copy it appended, and a delete does not stop
// between the \Deleted flag and the expunge.
func TestDraftLifecycleDisconnectDuringIMAPWriteCanFinish(t *testing.T) {
	t.Run("edit", func(t *testing.T) {
		require := require.New(t)
		hold := newProviderHold()
		fixture, addr := newHeldIMAPFixture(t, heldIMAPSession{onAppend: hold})
		adapter := fixture.grantedAdapter()
		created := createReviewDraft(t, fixture, adapter, "first text")
		daemon := startDraftDaemon(t, adapter, fixture.store)

		daemon.disconnectDuringWrite(t, hold,
			api.CLIRunDraftEditCommand, created.DraftID, "--revision", "1", "--body", "second text", "--json")
		close(hold.release)
		daemon.waitIdle(t)

		draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
		require.NoError(err)
		require.Equal(int64(2), draft.Revision, "the appended copy is published")
		_, err = runReviewLifecycle(t, adapter, api.CLIRunDraftRecoverCommand, created.DraftID, "--revision", "2", "--json")
		require.NoError(err)
		require.Equal(uint32(1), reviewDraftMailboxCount(t, addr))
	})
	t.Run("delete", func(t *testing.T) {
		require := require.New(t)
		hold := newProviderHold()
		fixture, addr := newHeldIMAPFixture(t, heldIMAPSession{onStore: hold})
		adapter := fixture.grantedAdapter()
		created := createReviewDraft(t, fixture, adapter, "first text")
		daemon := startDraftDaemon(t, adapter, fixture.store)

		daemon.disconnectDuringWrite(t, hold,
			api.CLIRunDraftDeleteCommand, created.DraftID, "--revision", "1", "--json")
		close(hold.release)
		daemon.waitIdle(t)

		draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
		require.NoError(err)
		require.NotNil(draft.DiscardedAt)
		require.Nil(draft.Pending)
		require.Zero(reviewDraftMailboxCount(t, addr))
	})
}
