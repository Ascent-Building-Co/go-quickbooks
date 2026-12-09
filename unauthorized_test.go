package quickbooks

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// company is an API that answers 401, as Intuit does for a revoked token,
// to every access token but the ones it accepts.
type company struct {
	*httptest.Server
	mu      sync.Mutex
	accepts map[string]bool
	status  int // sent in place of 401 to a token it doesn't accept; 0 is 401
	tokens  []string
	bodies  []string
}

// What Intuit answered a call with a revoked access token, in the sandbox
// on 2026-12-06.
const tokenRevoked = `{"warnings":null,"intuitObject":null,"fault":{"error":[{"message":"message=AuthenticationFailed; errorCode=003200; statusCode=401","detail":"Token revoked","code":"3200","element":null}],"type":"AUTHENTICATION"},"time":1796623072744}`

func newCompany(t *testing.T, accepts ...string) *company {
	t.Helper()
	a := &company{accepts: map[string]bool{}}
	for _, token := range accepts {
		a.accepts[token] = true
	}
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		a.mu.Lock()
		a.tokens = append(a.tokens, token)
		a.bodies = append(a.bodies, string(body))
		ok, status := a.accepts[token], a.status
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !ok {
			if status == 0 {
				status = http.StatusUnauthorized
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(tokenRevoked))
			return
		}
		_, _ = w.Write([]byte(`{"Customer":{"Id":"11","DisplayName":"Ada"}}`))
	}))
	t.Cleanup(a.Close)
	return a
}

func (a *company) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.tokens...)
}

// client is a client for the API and the token endpoint.
func (a *company) client(t *testing.T, e *tokenEndpoint, opts ...Option) *Client {
	t.Helper()
	opts = append([]Option{WithBaseURL(a.URL + "/v3/company"), WithNoRateLimiting(),
		WithOAuthConfig("client-id", "client-secret", "https://cb", "", e.URL, AccountingScope)}, opts...)
	c, err := NewClient(opts...)
	require.NoError(t, err)
	return c
}

// live is a token that has an hour to run.
func live() *oauth2.Token {
	return &oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)}
}

// Intuit refuses a revoked access token at once, an hour before it would
// have been refreshed. The 401 leads to a refresh now, and the request is
// sent again with the new token.
func TestA401RefreshesAndSendsTheRequestAgain(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed)
	c := a.client(t, e)
	var s seen
	src, err := c.WatchedTokenSource(context.Background(), live(), s.changed)
	require.NoError(t, err)

	customer, err := c.Company("123", src).Customers().Get(context.Background(), "11")
	require.NoError(t, err)
	assert.Equal(t, "11", customer.Id)
	assert.Equal(t, []string{"access-1", "access-2"}, a.sent())
	assert.Equal(t, []string{"refresh-1"}, e.refreshes())
	require.Len(t, s.all(), 1, "the refresh was not reported")
	assert.Equal(t, "refresh-2", s.all()[0].RefreshToken)
}

// The source TokenSource gives does the same.
func TestA401RefreshesWithTheStockTokenSource(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed)
	c := a.client(t, e)
	src, err := c.TokenSource(context.Background(), live())
	require.NoError(t, err)

	_, err = c.Company("123", src).Customers().Get(context.Background(), "11")
	require.NoError(t, err)
	assert.Equal(t, []string{"access-1", "access-2"}, a.sent())
}

// A revoked connection: the refresh is refused, and the caller is told so
// at the first 401, not an hour later.
func TestA401WhoseRefreshIsRefusedIsTokenRefused(t *testing.T) {
	a := newCompany(t)
	e := newTokenEndpoint(t, invalidGrant)
	c := a.client(t, e)
	src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)

	_, err = c.Company("123", src).Customers().Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrTokenRefused)
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"access-1"}, a.sent(), "the request was sent again")
}

// A 401 a new token doesn't cure comes back as it is, and doesn't cost a
// refresh on every request after it: one a minute at most.
func TestA401ThatANewTokenDoesNotCure(t *testing.T) {
	a := newCompany(t)
	e := newTokenEndpoint(t, refreshed, `{"access_token":"access-3","token_type":"Bearer","refresh_token":"refresh-3","expires_in":3600}`)
	c := a.client(t, e)
	src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)
	now := time.Now()
	src.(*refreshingSource).now = func() time.Time { return now }
	customers := c.Company("123", src).Customers()

	_, err = customers.Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.NotErrorIs(t, err, ErrTokenRefused)
	var apiErr *APIError
	require.True(t, errors.As(err, &apiErr), "%v", err)
	assert.Equal(t, []string{"access-1", "access-2"}, a.sent())

	now = now.Add(59 * time.Second)
	_, err = customers.Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"access-1", "access-2", "access-2"}, a.sent())
	assert.Len(t, e.refreshes(), 1, "a refresh within a minute of the last")

	now = now.Add(2 * time.Second)
	_, err = customers.Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"access-1", "access-2", "access-2", "access-2", "access-3"}, a.sent())
	assert.Equal(t, []string{"refresh-1", "refresh-2"}, e.refreshes())
}

// A token source of the caller's own can't be told to refresh.
func TestA401WithTheCallersOwnTokenSourceIsLeftAlone(t *testing.T) {
	a := newCompany(t)
	e := newTokenEndpoint(t)
	c := a.client(t, e)
	src := oauth2.StaticTokenSource(live())

	_, err := c.Company("123", src).Customers().Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"access-1"}, a.sent())
}

// wrapped is a caller's wrapper around one of the library's sources. bare
// hides Rejected; passing does what TokenRejecter asks.
type bare struct{ oauth2.TokenSource }

type passing struct {
	oauth2.TokenSource
	told []error
}

func (p *passing) Rejected(accessToken string) (bool, error) {
	fresh, err := p.TokenSource.(TokenRejecter).Rejected(accessToken)
	p.told = append(p.told, err)
	return fresh, err
}

// A wrapper that passes Rejected on keeps the refresh, and is the one told
// of a refusal. One that doesn't is used as it is.
func TestA401ThroughAWrappedTokenSource(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed)
	c := a.client(t, e)
	inner, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)
	require.Implements(t, (*TokenRejecter)(nil), inner)
	stock, err := c.TokenSource(context.Background(), live())
	require.NoError(t, err)
	require.Implements(t, (*TokenRejecter)(nil), stock)

	_, err = c.Company("123", bare{inner}).Customers().Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"access-1"}, a.sent())

	wrapper := &passing{TokenSource: inner}
	_, err = c.Company("123", wrapper).Customers().Get(context.Background(), "11")
	require.NoError(t, err)
	assert.Equal(t, []string{"access-1", "access-1", "access-2"}, a.sent())
	assert.Equal(t, []error{nil}, wrapper.told)

	refused := newTokenEndpoint(t, invalidGrant)
	c = newCompany(t).client(t, refused)
	inner, err = c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)
	wrapper = &passing{TokenSource: inner}
	_, err = c.Company("123", wrapper).Customers().Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrTokenRefused)
	require.Len(t, wrapper.told, 1)
	assert.ErrorIs(t, wrapper.told[0], ErrTokenRefused)
}

// Only a 401 says the token wasn't accepted.
func TestAnotherRefusalDoesNotRefresh(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusBadRequest, http.StatusInternalServerError} {
		a := newCompany(t)
		a.status = status
		e := newTokenEndpoint(t)
		c := a.client(t, e)
		src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
		require.NoError(t, err)

		_, err = c.Company("123", src).Customers().Get(context.Background(), "11")
		require.Error(t, err)
		assert.Equal(t, []string{"access-1"}, a.sent(), "status %d", status)
		assert.Empty(t, e.refreshes(), "status %d", status)
	}
}

// The second sending carries the whole body again.
func TestA401SendsABodyAgainInFull(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed)
	c := a.client(t, e)
	src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)

	_, err = c.Company("123", src).Customers().Create(context.Background(), Customer{DisplayName: Ptr("Ada")})
	require.NoError(t, err)
	a.mu.Lock()
	defer a.mu.Unlock()
	require.Len(t, a.bodies, 2)
	assert.Contains(t, a.bodies[0], `"DisplayName":"Ada"`)
	assert.Equal(t, a.bodies[0], a.bodies[1])
}

// A body that can't be read twice is not sent twice. The token is still
// refreshed, so the next request works, and a refusal is still reported.
func TestA401WithABodyThatCannotBeSentAgain(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed)
	c := a.client(t, e)
	src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)

	once := io.MultiReader(bytes.NewReader([]byte("part")))
	_, err = c.doMultipart(context.Background(), "123", "upload", src, nil, once, "multipart/form-data; boundary=x")
	assert.ErrorIs(t, err, ErrUnauthorized)
	assert.Equal(t, []string{"access-1"}, a.sent())
	assert.Equal(t, []string{"refresh-1"}, e.refreshes())

	_, err = c.Company("123", src).Customers().Get(context.Background(), "11")
	require.NoError(t, err)
	assert.Equal(t, []string{"access-1", "access-2"}, a.sent())

	refused := newTokenEndpoint(t, invalidGrant)
	c = a.client(t, refused)
	src, err = c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)
	_, err = c.doMultipart(context.Background(), "123", "upload", src, nil, io.MultiReader(bytes.NewReader([]byte("part"))), "multipart/form-data; boundary=x")
	assert.ErrorIs(t, err, ErrTokenRefused)
}

// A download is asked for again too.
func TestA401RefreshesAndAsksForAStreamAgain(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed)
	c := a.client(t, e)
	src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)

	stream, err := c.doStream(context.Background(), http.MethodGet, "123", "invoice/1/pdf", src, nil, "application/pdf")
	require.NoError(t, err)
	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Contains(t, string(body), "Ada")
	assert.Equal(t, []string{"access-1", "access-2"}, a.sent())

	refused := newTokenEndpoint(t, invalidGrant)
	a = newCompany(t)
	c = a.client(t, refused)
	src, err = c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)
	_, err = c.doStream(context.Background(), http.MethodGet, "123", "invoice/1/pdf", src, nil, "application/pdf")
	assert.ErrorIs(t, err, ErrTokenRefused)
}

// Many requests refused with the same token cause one refresh between them.
func TestA401FromManyRequestsRefreshesOnce(t *testing.T) {
	a := newCompany(t, "access-2")
	e := newTokenEndpoint(t, refreshed) // a second refresh fails the test
	c := a.client(t, e)
	src, err := c.WatchedTokenSource(context.Background(), live(), func(*oauth2.Token) {})
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Company("123", src).Customers().Get(context.Background(), "11")
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	assert.Len(t, e.refreshes(), 1)
}

// A token endpoint that doesn't answer holds a refresh for the limit and
// no longer. The failure is not a refusal: the token may be good.
func TestARefreshIsGivenUpAfterItsTimeLimit(t *testing.T) {
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(hung.Close)
	t.Cleanup(func() { close(release) })
	c, err := NewClient(WithOAuthConfig("client-id", "client-secret", "https://cb", "", hung.URL, AccountingScope),
		WithTokenRefreshTimeout(50*time.Millisecond))
	require.NoError(t, err)

	for name, build := range map[string]func() (oauth2.TokenSource, error){
		"stock": func() (oauth2.TokenSource, error) {
			return c.TokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"})
		},
		"watched": func() (oauth2.TokenSource, error) {
			return c.WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, func(*oauth2.Token) {})
		},
	} {
		src, err := build()
		require.NoError(t, err, name)
		start := time.Now()
		_, err = src.Token()
		require.Error(t, err, name)
		assert.Less(t, time.Since(start), 5*time.Second, name)
		assert.ErrorIs(t, err, context.DeadlineExceeded, name)
		assert.NotErrorIs(t, err, ErrTokenRefused, name)
	}
}

func TestTheRefreshTimeLimitDefaultsToThirtySeconds(t *testing.T) {
	c, err := NewClient()
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, DefaultTokenRefreshTimeout)
	assert.Equal(t, DefaultTokenRefreshTimeout, c.tokenRefreshTimeout)

	_, err = NewClient(WithTokenRefreshTimeout(0))
	assert.Error(t, err, "a refresh with no time to run")
	_, err = NewClient(WithTokenRefreshTimeout(-time.Second))
	assert.Error(t, err)
}
