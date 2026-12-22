package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/config"
)

func TestCredentialRateLimitKeysAreSeparatePerIdentity(t *testing.T) {
	key := func(auth requestAuthentication) string {
		value, ok := credentialRateLimitKey(auth)
		require.True(t, ok, "%+v", auth)
		return value
	}
	named := func(name string) requestAuthentication {
		return requestAuthentication{Mode: AuthModeAPIKey, Principal: authz.Principal{Kind: authz.PrincipalAPIKey, Name: name, Role: authz.RoleMember}}
	}
	token := func(issuer, subject string) requestAuthentication {
		return requestAuthentication{Mode: AuthModeToken, Principal: authz.Principal{Kind: authz.PrincipalUser, Email: subject + "@example.test", IdentityIssuer: issuer, IdentitySubject: subject, Role: authz.RoleMember}}
	}
	acting := func(email string) requestAuthentication {
		return requestAuthentication{Mode: AuthModeAPIKey, Principal: authz.Principal{Kind: authz.PrincipalUser, Email: email, Role: authz.RoleMember}}
	}
	assert.NotEqual(t, key(named("alice-key")), key(named("bob-key")))
	first := key(named("alice-key"))
	assert.Equal(t, first, key(named("alice-key")), "a key keeps its bucket across requests")
	assert.NotEqual(t, key(token("https://idp.example.test", "alice")), key(token("https://idp.example.test", "bob")))
	assert.NotEqual(t, key(token("https://idp-a.example.test", "same")), key(token("https://idp-b.example.test", "same")))
	assert.NotEqual(t, key(acting("alice@example.test")), key(acting("bob@example.test")))
	assert.Equal(t, key(acting("Alice@Example.test")), key(acting("alice@example.test")))
	assert.NotEqual(t, key(named("alice-key")), key(token("https://idp.example.test", "alice")))
	assert.Equal(t, "owner", key(requestAuthentication{Mode: AuthModeAPIKey}), "a principal without a name falls back to the shared bucket; configuration requires names, so no real key reaches it")
	_, ok := credentialRateLimitKey(requestAuthentication{Mode: AuthModeToken})
	assert.False(t, ok, "a token with no identity falls back to the client IP")
}

func TestLoopbackRateLimitExemptionIncludesTokens(t *testing.T) {
	srv := &Server{}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	request.RemoteAddr = "127.0.0.1:4242"
	assert.True(t, srv.loopbackRateLimitExemptWithAuth(request, requestAuthentication{Mode: AuthModeToken}))
	assert.True(t, srv.loopbackRateLimitExemptWithAuth(request, requestAuthentication{Mode: AuthModeAPIKey}))
	assert.False(t, srv.loopbackRateLimitExemptWithAuth(request, requestAuthentication{Mode: AuthModeRequired}))
}

// Two identities behind one proxy address must not share a rate-limit budget:
// the real middleware keys each named key, and the server key, on its own.
func TestRateLimitMiddlewareSeparatesNamedKeys(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	authRPS := 1.0
	authBurst := 1
	srv := NewServer(&config.Config{
		Server: config.ServerConfig{APIKey: "server-secret-value", AuthRateLimitRPS: &authRPS, AuthRateLimitBurst: &authBurst},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "alice-key", Key: "alice-secret-value", Role: string(authz.RoleMember)},
			{Name: "bob-key", Key: "bob-secret-value", Role: string(authz.RoleMember)},
		}},
	}, &mockStore{}, nil, testLogger())
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.authRateLimiter.rate = 0 // no refill: a spent burst stays spent

	get := func(key string) int {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		req.RemoteAddr = "198.51.100.10:43210"
		req.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w.Code
	}
	require.Equal(http.StatusOK, get("alice-secret-value"))
	require.Equal(http.StatusTooManyRequests, get("alice-secret-value"), "alice spent her own budget")
	require.Equal(http.StatusOK, get("bob-secret-value"), "bob has his own budget")
	require.Equal(http.StatusTooManyRequests, get("bob-secret-value"))
	require.Equal(http.StatusOK, get("server-secret-value"), "the server key has its own budget")
}
