package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type legacyOCRHTTPFixture struct {
	*store.Store

	search func(authz.Principal, store.LegacyOCRSearchRequest) (store.LegacyOCRSearchResponse, error)
}

func (f legacyOCRHTTPFixture) SearchLegacyOCR(_ context.Context, principal authz.Principal, request store.LegacyOCRSearchRequest) (store.LegacyOCRSearchResponse, error) {
	return f.search(principal, request)
}

func TestLegacyOCRSearchRouteKeepsAuthenticatedPrincipal(t *testing.T) {
	f := storetest.New(t)
	called := false
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	backend := legacyOCRHTTPFixture{Store: f.Store, search: func(principal authz.Principal, request store.LegacyOCRSearchRequest) (store.LegacyOCRSearchResponse, error) {
		called = true
		require.Equal(t, authz.RoleViewer, principal.Role)
		require.Equal(t, int64(49), principal.UserID)
		require.Equal(t, []int64{f.Source.ID}, principal.VisibleSourceIDs)
		require.Equal(t, "synthetic witness", request.Query)
		require.Equal(t, "lexical", request.Mode)
		require.Equal(t, []int64{f.Source.ID + 1}, request.SourceIDs)
		return store.LegacyOCRSearchResponse{Results: []store.LegacyOCRSearchResult{}, EffectiveMode: "lexical"}, nil
	}}
	server := NewServerWithOptions(ServerOptions{Config: cfg, Store: backend, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{
		Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: 49,
		VisibleSourceIDs: []int64{f.Source.ID},
	})
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/documents/search?q=synthetic+witness&mode=lexical&source_id="+strconv.FormatInt(f.Source.ID+1, 10), nil)
	request.RemoteAddr = "192.0.2.1:1234"
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.True(t, called)
	var decoded store.LegacyOCRSearchResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &decoded))
	require.Empty(t, decoded.Results)
	require.Equal(t, "lexical", decoded.EffectiveMode)
}
