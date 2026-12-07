package quickbooks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// tokenEndpoint is a token endpoint that answers each refresh with the
// next of its answers, and remembers the refresh tokens it was sent.
type tokenEndpoint struct {
	*httptest.Server
	mu      sync.Mutex
	answers []string // JSON bodies; one starting with "!" is sent as a 400 without the "!"
	sent    []string
}

func newTokenEndpoint(t *testing.T, answers ...string) *tokenEndpoint {
	t.Helper()
	e := &tokenEndpoint{answers: answers}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		assert.Equal(t, "refresh_token", r.Form.Get("grant_type"))
		e.mu.Lock()
		defer e.mu.Unlock()
		e.sent = append(e.sent, r.Form.Get("refresh_token"))
		if len(e.answers) == 0 {
			t.Error("a refresh nobody expected")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		answer := e.answers[0]
		e.answers = e.answers[1:]
		w.Header().Set("Content-Type", "application/json")
		if answer[0] == '!' {
			w.WriteHeader(http.StatusBadRequest)
			answer = answer[1:]
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *tokenEndpoint) refreshes() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.sent...)
}

func (e *tokenEndpoint) client(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(WithOAuthConfig("client-id", "client-secret", "https://cb", "", e.URL, AccountingScope))
	require.NoError(t, err)
	return c
}

const (
	refreshed     = `{"access_token":"access-2","token_type":"Bearer","refresh_token":"refresh-2","expires_in":3600}`
	refreshedSame = `{"access_token":"access-2","token_type":"Bearer","expires_in":3600}`
	invalidGrant  = `!{"error":"invalid_grant","error_description":"Token revoked"}`
)

// seen collects what a WatchedTokenSource reports.
type seen struct {
	mu     sync.Mutex
	tokens []*oauth2.Token
}

func (s *seen) changed(t *oauth2.Token) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = append(s.tokens, t)
}

func (s *seen) all() []*oauth2.Token {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*oauth2.Token(nil), s.tokens...)
}

func TestWatchedTokenSourceHandsOutAValidTokenUnchanged(t *testing.T) {
	e := newTokenEndpoint(t)
	var s seen
	src, err := e.client(t).WatchedTokenSource(context.Background(),
		&oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(time.Hour)}, s.changed)
	require.NoError(t, err)
	for range 3 {
		tok, err := src.Token()
		require.NoError(t, err)
		assert.Equal(t, "access-1", tok.AccessToken)
	}
	assert.Empty(t, s.all(), "changed was called for a token nobody refreshed")
	assert.Empty(t, e.refreshes())
}

func TestWatchedTokenSourceReportsARefreshBeforeHandingItOut(t *testing.T) {
	e := newTokenEndpoint(t, refreshed)
	var s seen
	var src oauth2.TokenSource
	src, err := e.client(t).WatchedTokenSource(context.Background(),
		&oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(-time.Minute)}, s.changed)
	require.NoError(t, err)

	tok, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, "access-2", tok.AccessToken)
	assert.Equal(t, "refresh-2", tok.RefreshToken)
	assert.Equal(t, []string{"refresh-1"}, e.refreshes())
	// By the time Token returned, changed had been given the same token.
	got := s.all()
	require.Len(t, got, 1)
	assert.Equal(t, "access-2", got[0].AccessToken)
	assert.Equal(t, "refresh-2", got[0].RefreshToken)

	// The refreshed token is reused, and not reported again.
	tok, err = src.Token()
	require.NoError(t, err)
	assert.Equal(t, "access-2", tok.AccessToken)
	assert.Len(t, s.all(), 1)
	assert.Len(t, e.refreshes(), 1)
}

// Intuit doesn't replace the refresh token at every refresh. The caller is
// still told, and is given the refresh token that goes on working.
func TestWatchedTokenSourceReportsARefreshThatKeepsTheRefreshToken(t *testing.T) {
	e := newTokenEndpoint(t, refreshedSame)
	var s seen
	src, err := e.client(t).WatchedTokenSource(context.Background(),
		&oauth2.Token{AccessToken: "access-1", RefreshToken: "refresh-1", Expiry: time.Now().Add(-time.Minute)}, s.changed)
	require.NoError(t, err)
	_, err = src.Token()
	require.NoError(t, err)
	got := s.all()
	require.Len(t, got, 1)
	assert.Equal(t, "access-2", got[0].AccessToken)
	assert.Equal(t, "refresh-1", got[0].RefreshToken)
}

// A stored token is a refresh token alone.
func TestWatchedTokenSourceRefreshesATokenWithOnlyARefreshToken(t *testing.T) {
	e := newTokenEndpoint(t, refreshed)
	var s seen
	src, err := e.client(t).WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, s.changed)
	require.NoError(t, err)
	assert.Empty(t, e.refreshes(), "refreshed before a token was asked for")
	tok, err := src.Token()
	require.NoError(t, err)
	assert.Equal(t, "access-2", tok.AccessToken)
	assert.Equal(t, []string{"refresh-1"}, e.refreshes())
	assert.Len(t, s.all(), 1)
}

func TestWatchedTokenSourceARefusedRefresh(t *testing.T) {
	e := newTokenEndpoint(t, invalidGrant, refreshed)
	var s seen
	src, err := e.client(t).WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, s.changed)
	require.NoError(t, err)

	tok, err := src.Token()
	assert.Nil(t, tok)
	assert.ErrorIs(t, err, ErrTokenRefused)
	assert.ErrorIs(t, err, ErrUnauthorized)
	var retrieve *oauth2.RetrieveError
	require.True(t, errors.As(err, &retrieve), "the authorization server's answer is not reachable")
	assert.Equal(t, "invalid_grant", retrieve.ErrorCode)
	assert.Empty(t, s.all(), "changed was called for a refresh that was refused")

	// The source is not broken by it: the next call asks again.
	tok, err = src.Token()
	require.NoError(t, err)
	assert.Equal(t, "access-2", tok.AccessToken)
	assert.Len(t, s.all(), 1)
}

func TestWatchedTokenSourceAnotherFailureIsNotARefusal(t *testing.T) {
	e := newTokenEndpoint(t, `!{"error":"invalid_client"}`)
	var s seen
	src, err := e.client(t).WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, s.changed)
	require.NoError(t, err)
	_, err = src.Token()
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTokenRefused)
	assert.NotErrorIs(t, err, ErrUnauthorized)
	assert.Empty(t, s.all())
}

func TestWatchedTokenSourceRefreshesOnceForManyCallers(t *testing.T) {
	e := newTokenEndpoint(t, refreshed)
	var calls atomic.Int32
	var inChanged atomic.Int32
	src, err := e.client(t).WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, func(*oauth2.Token) {
		if inChanged.Add(1) != 1 {
			t.Error("two calls of changed at once")
		}
		time.Sleep(10 * time.Millisecond)
		inChanged.Add(-1)
		calls.Add(1)
	})
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tok, err := src.Token()
			if err != nil || tok.AccessToken != "access-2" {
				t.Errorf("Token = %v, %v", tok, err)
			}
			// Whoever gets the token, changed has already returned.
			if calls.Load() != 1 {
				t.Errorf("a token was handed out after %d calls of changed", calls.Load())
			}
		}()
	}
	wg.Wait()
	assert.Len(t, e.refreshes(), 1)
	assert.EqualValues(t, 1, calls.Load())
}

func TestWatchedTokenSourceRefusesWhatItCannotUse(t *testing.T) {
	e := newTokenEndpoint(t)
	c := e.client(t)
	_, err := c.WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, nil)
	assert.Error(t, err, "no changed")
	_, err = c.WatchedTokenSource(context.Background(), nil, func(*oauth2.Token) {})
	assert.Error(t, err, "no token")

	bare, err := NewClient()
	require.NoError(t, err)
	_, err = bare.WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, func(*oauth2.Token) {})
	assert.ErrorIs(t, err, ErrOAuthConfigNotSet)
}

// Through a request, with the stock token source and with the watched one.
func TestARequestWithARefusedRefreshIsTokenRefused(t *testing.T) {
	e := newTokenEndpoint(t, invalidGrant, invalidGrant)
	c, err := NewClient(WithBaseURL("http://127.0.0.1:1/v3/company"), WithNoRateLimiting(),
		WithOAuthConfig("client-id", "client-secret", "https://cb", "", e.URL, AccountingScope))
	require.NoError(t, err)
	stock, err := c.TokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"})
	require.NoError(t, err)
	watched, err := c.WatchedTokenSource(context.Background(), &oauth2.Token{RefreshToken: "refresh-1"}, func(*oauth2.Token) {})
	require.NoError(t, err)
	for name, src := range map[string]oauth2.TokenSource{"stock": stock, "watched": watched} {
		_, err := c.Company("123", src).Customers().Get(context.Background(), "11")
		assert.ErrorIs(t, err, ErrTokenRefused, name)
		assert.ErrorIs(t, err, ErrUnauthorized, name)
	}
}
