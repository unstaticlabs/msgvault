package mcp

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestRetainedDocumentSearchMCPDaemonRoundTrip(t *testing.T) {
	t.Parallel()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/api/v1/documents/search", request.URL.Path)
		query := request.URL.Query()
		assert.Equal(t, "été", query.Get("q"))
		assert.Equal(t, "7", query.Get("source_id"))
		assert.Equal(t, "19", query.Get("attachment_id"))
		assert.Equal(t, "synthetic-next", query.Get("cursor"))
		assert.Equal(t, "2026-11-01T00:00:00Z", query.Get("after"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[],"revision":1,"effective_mode":"lexical"}`))
	}))
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })

	catalog := toolsByName(t, rawListTools(t, ServeOptions{DocumentSearcher: client}, false))
	require.Contains(t, catalog, ToolSearchDocuments)
	assert.ElementsMatch(t, []any{"auto", "lexical"}, toolInputProperty(t, catalog[ToolSearchDocuments], "mode")["enum"])
	assert.NotContains(t, toolsByName(t, rawListTools(t, ServeOptions{}, false)), ToolSearchDocuments)

	handler := &handlers{documentSearcher: client}
	result := runTool[generated.LegacyOCRSearchResponse](t, ToolSearchDocuments, handler.searchDocuments, map[string]any{
		"query": "été", "source_ids": []any{float64(7)}, "attachment_id": float64(19),
		"cursor": "synthetic-next", "after": "2026-11-01",
	})
	assert.Equal(t, "lexical", result.EffectiveMode)
	assert.Empty(t, result.Results)
}
