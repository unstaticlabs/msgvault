package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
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
	assert.Equal(t, "owner", key(requestAuthentication{Mode: AuthModeAPIKey}), "an unnamed key keeps the shared bucket")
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
