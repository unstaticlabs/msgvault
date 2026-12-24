package mcp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query/querytest"
)

// The tool gives the reason that the daemon gives, and not an internal error.
func TestPersonRelationshipToolReportsTheAnswerOfTheDaemon(t *testing.T) {
	const contact = `{"id":7,"display_label":"Example","activity_count":3}`
	for name, test := range map[string]struct {
		contactStatus, calendarStatus int
		body, want                    string
	}{
		"no contact": {
			http.StatusNotFound, 0, `{"error":"participant_not_found","message":"Participant cluster not found"}`,
			"observed contact was not found",
		},
		"no calendar": {
			http.StatusOK, http.StatusNotFound, `{"error":"participant_not_found","message":"Participant cluster not found"}`,
			"participant_not_found: this contact has no relationship calendar",
		},
		"contact without a cache": {
			http.StatusServiceUnavailable, 0,
			`{"error":"analytical_cache_unavailable","message":"The analytical cache is being prepared","readiness":"building"}`,
			"analytical_cache_unavailable: The analytical cache is being prepared",
		},
		"calendar without a cache": {
			http.StatusOK, http.StatusServiceUnavailable,
			`{"error":"analytical_cache_unavailable","message":"The committed analytical cache is unavailable","readiness":"absent"}`,
			"analytical_cache_unavailable: The committed analytical cache is unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				status, body := test.contactStatus, test.body
				if strings.HasSuffix(r.URL.Path, "/calendar") {
					status = test.calendarStatus
				} else if status == http.StatusOK {
					body = contact
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, err := w.Write([]byte(body))
				assert.NoError(t, err)
			}))
			t.Cleanup(daemon.Close)
			client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, APIKey: "limited-key", AllowInsecure: true})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })
			opts := ServeOptions{Engine: &querytest.MockEngine{}, PeopleBackend: daemonclient.NewPeopleBrowser(daemonclient.NewEngineAdapter(client))}
			response := rawModernCall(t, opts, HTTPOptions{}, "tools/call", map[string]any{
				"name": ToolGetPersonRelationship, "arguments": map[string]any{"participant_id": 7},
			})
			assert.Empty(t, response.Error)
			assert.Equal(t, true, response.Result["isError"])
			assert.Contains(t, fmt.Sprint(response.Result["content"]), test.want)
		})
	}
}
