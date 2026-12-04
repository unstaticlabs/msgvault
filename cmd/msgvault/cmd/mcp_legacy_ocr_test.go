package cmd

import (
	"log/slog"
	"net/http/httptest"
	"slices"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
)

func TestMCPDiscoversRetainedOCRFromNativeDaemon(t *testing.T) {
	config := config.NewDefaultConfig()
	config.Server.APIKey = "synthetic-ocr-catalog-test"
	router := api.NewServerWithOptions(api.ServerOptions{Config: config, Logger: slog.New(slog.DiscardHandler)}).Router()
	daemon := httptest.NewServer(router)
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, APIKey: config.Server.APIKey, AllowInsecure: true, HTTPClient: daemon.Client()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	opts := daemonMCPServeOptions(t.Context(), client, nil)
	require.NotNil(t, opts.DocumentSearcher)
	session := openCalendarArchiveSession(t, opts)
	catalog, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(catalog.Tools, func(tool *sdkmcp.Tool) bool {
		return tool.Name == mcpserver.ToolSearchDocuments
	}))
}
