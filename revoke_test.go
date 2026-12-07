package quickbooks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// revokeServers is a discovery endpoint and the revocation endpoint its
// document names.
type revokeServers struct {
	discovery, revocation *httptest.Server
	mu                    sync.Mutex
	revoked               []string // token values received
	basicAuth             []string
	status                int    // what the revocation endpoint answers; 0 is 200
	body                  string // what it says with that status; "" is Intuit's invalid_token
	endpoint              string // what the document names; "" is the revocation server
	noEndpoint            bool
}

func newRevokeServers(t *testing.T) *revokeServers {
	t.Helper()
	s := &revokeServers{}
	s.revocation = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		user, pass, _ := r.BasicAuth()
		s.mu.Lock()
		s.revoked = append(s.revoked, body["token"])
		s.basicAuth = append(s.basicAuth, user+":"+pass)
		status, answer := s.status, s.body
		s.mu.Unlock()
		if answer == "" {
			// What Intuit answered a revoke of a token already revoked,
			// in the sandbox on 2026-12-06.
			answer = `{"error":"invalid_token","error_description":"The token could not be revoked."}`
		}
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(answer))
		}
	}))
	t.Cleanup(s.revocation.Close)
	s.discovery = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"), "the client secret was sent to the discovery endpoint")
		endpoint := s.endpoint
		if endpoint == "" {
			endpoint = s.revocation.URL
		}
		doc := map[string]string{"issuer": "https://oauth.platform.intuit.com/op/v1"}
		if !s.noEndpoint {
			doc["revocation_endpoint"] = endpoint
		}
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(s.discovery.Close)
	return s
}

func (s *revokeServers) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.revoked...)
}

// local lets a test's own servers pass the host check, and nothing else.
func (s *revokeServers) client(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(WithOAuthConfig("client-id", "client-secret", "https://cb", "", "", AccountingScope))
	require.NoError(t, err)
	c.trustedEndpoint = func(u *url.URL) bool {
		return u.String() == s.discovery.URL || u.String() == s.revocation.URL
	}
	return c
}

func TestRevoke(t *testing.T) {
	s := newRevokeServers(t)
	require.NoError(t, s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1"))
	assert.Equal(t, []string{"refresh-1"}, s.got())
	assert.Equal(t, []string{"client-id:client-secret"}, s.basicAuth)
}

// As shipped, only Intuit's own hosts are trusted: a local server is not.
func TestRevokeRefusesADiscoveryEndpointThatIsNotIntuits(t *testing.T) {
	s := newRevokeServers(t)
	discoveryCalls := 0
	s.discovery.Config.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { discoveryCalls++ })
	c, err := NewClient(WithOAuthConfig("client-id", "client-secret", "https://cb", "", "", AccountingScope))
	require.NoError(t, err)
	err = c.Revoke(context.Background(), s.discovery.URL, "refresh-1")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "refresh-1")
	assert.Zero(t, discoveryCalls, "a discovery endpoint that isn't Intuit's was asked")
	assert.Empty(t, s.got())
}

func TestRevokeRefusesARevocationEndpointThatIsNotIntuits(t *testing.T) {
	s := newRevokeServers(t)
	// Another server, which the test's check does not let through.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the token was sent to an endpoint that was not trusted")
	}))
	defer other.Close()
	s.endpoint = other.URL
	err := s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "refresh-1")
	assert.Empty(t, s.got())
}

func TestRevokeRefusesADocumentWithNoRevocationEndpoint(t *testing.T) {
	s := newRevokeServers(t)
	s.noEndpoint = true
	err := s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "names no revocation endpoint")
	assert.Empty(t, s.got())
}

// A redirect is not followed: it would carry the token to a host nobody
// checked.
func TestRevokeDoesNotFollowARedirect(t *testing.T) {
	s := newRevokeServers(t)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the token followed a redirect")
	}))
	defer elsewhere.Close()
	s.revocation.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
	})
	err := s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1")
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr), "%v", err)
	assert.Equal(t, http.StatusTemporaryRedirect, apiErr.StatusCode)
}

func TestRevokeReturnsTheEndpointsRefusalAsAnAPIError(t *testing.T) {
	s := newRevokeServers(t)
	s.status = http.StatusBadRequest
	err := s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1")
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr), "%v", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.NotContains(t, err.Error(), "refresh-1")
	assert.NotContains(t, err.Error(), "client-secret")
}

// A token Intuit calls invalid is already revoked or expired: there is
// nothing left to end, and a caller can treat the connection as gone.
func TestRevokeOfATokenIntuitCallsInvalidIsErrTokenInvalid(t *testing.T) {
	s := newRevokeServers(t)
	s.status = http.StatusBadRequest
	err := s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1")
	require.ErrorIs(t, err, ErrTokenInvalid)
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr), "it is still the endpoint's answer: %v", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.NotContains(t, err.Error(), "refresh-1")

	c := s.client(t)
	assert.ErrorIs(t, c.RevokeToken(context.Background(), s.revocation.URL, "refresh-1"), ErrTokenInvalid)
}

// Any other refusal may be one that a second try mends, or a fault of the
// caller's: the token may still work.
func TestRevokeRefusedOtherwiseIsNotErrTokenInvalid(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"another error":       {http.StatusBadRequest, `{"error":"invalid_request"}`},
		"the client refused":  {http.StatusUnauthorized, `{"error":"invalid_client"}`},
		"a server fault":      {http.StatusInternalServerError, `{"error":"invalid_token"}`},
		"not JSON":            {http.StatusBadRequest, `invalid_token`},
		"the word in a field": {http.StatusBadRequest, `{"error":"invalid_request","error_description":"invalid_token"}`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRevokeServers(t)
			s.status, s.body = answer.status, answer.body
			err := s.client(t).Revoke(context.Background(), s.discovery.URL, "refresh-1")
			require.Error(t, err)
			assert.NotErrorIs(t, err, ErrTokenInvalid)
			var apiErr *APIError
			assert.True(t, errors.As(err, &apiErr), "%v", err)
		})
	}
}

func TestRevokeRefusesWhatItCannotUse(t *testing.T) {
	s := newRevokeServers(t)
	asked := 0
	document := s.discovery.Config.Handler
	s.discovery.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		document.ServeHTTP(w, r)
	})
	assert.Error(t, s.client(t).Revoke(context.Background(), s.discovery.URL, ""), "no token")
	assert.Zero(t, asked, "the discovery endpoint was asked with nothing to revoke")
	bare, err := NewClient()
	require.NoError(t, err)
	assert.ErrorIs(t, bare.Revoke(context.Background(), s.discovery.URL, "refresh-1"), ErrOAuthConfigNotSet)
	assert.Empty(t, s.got())
}

func TestIntuitEndpoint(t *testing.T) {
	for address, want := range map[string]bool{
		DiscoveryEndpointSandbox:                                   true,
		DiscoveryEndpointProduction:                                true,
		"https://developer.api.intuit.com/v2/oauth2/tokens/revoke": true,
		"https://intuit.com/revoke":                                true,
		"https://INTUIT.com/revoke":                                true,
		"https://developer.api.intuit.com:443/revoke":              true,
		"http://developer.api.intuit.com/v2/oauth2/tokens/revoke":  false, // not https
		"https://notintuit.com/revoke":                             false, // ends in the letters only
		"https://intuit.com.example.org/revoke":                    false,
		"https://api.intuit.com.example.org/revoke":                false,
		"https://example.org/intuit.com":                           false,
		"https://example.org/?h=developer.api.intuit.com":          false,
		"https://user@example.org/revoke":                          false,
		"https://developer.api.intuit.com@example.org/revoke":      false, // intuit is the user name
		"https://user:pass@developer.api.intuit.com/revoke":        false, // credentials in an address
		"https://127.0.0.1/revoke":                                 false,
		"https://intuit.com./revoke":                               false,
		"//developer.api.intuit.com/revoke":                        false,
		"developer.api.intuit.com/revoke":                          false,
		"":                                                         false,
	} {
		u, err := url.Parse(address)
		require.NoError(t, err, address)
		assert.Equal(t, want, intuitEndpoint(u), address)
	}
}
