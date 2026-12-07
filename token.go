package quickbooks

import (
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// WatchedTokenSource is TokenSource, and calls changed with each token a
// refresh returns, before that token is handed out. Intuit can replace the
// refresh token at any refresh, and the one before it stops working a day
// later, so the caller must store what it is given: the token's
// RefreshToken is the one that goes on working, whether or not it changed.
//
// changed is called from whichever call of Token caused the refresh, and
// one call at a time. The token given to WatchedTokenSource is not
// reported. A token holding only a refresh token is refreshed at its first
// use, which is how a stored token is brought back.
//
// A refresh Intuit refuses fails Token with an error that is
// ErrTokenRefused. Each refresh is given the client's token refresh timeout
// (WithTokenRefreshTimeout), under ctx; one that runs out of time is not a
// refusal.
//
// When the API answers a request 401, the access token it was sent is
// dropped and refreshed at once, and the request is sent once more with the
// new one. Intuit refuses a revoked access token long before it expires, so
// this is how a revoked connection is found at the first request: the
// refresh is refused, and the request fails as ErrTokenRefused. A 401 the
// new token doesn't cure comes back as ErrUnauthorized, and a token is not
// refreshed for a 401 within a minute of its last refresh. A request whose
// body can't be read twice is not sent again, though the token is still
// refreshed. A token source that wraps this one must pass Rejected on to
// keep this: see TokenRejecter. Requires WithOAuthConfig.
func (c *Client) WatchedTokenSource(ctx context.Context, token *oauth2.Token, changed func(*oauth2.Token)) (oauth2.TokenSource, error) {
	if c.oauthConfig == nil {
		return nil, ErrOAuthConfigNotSet
	}
	if token == nil {
		return nil, errors.New("quickbooks: a watched token source needs a token")
	}
	if changed == nil {
		return nil, errors.New("quickbooks: a watched token source needs somewhere to report a refresh")
	}
	return c.newRefreshingSource(ctx, token, changed), nil
}

// minForcedRefresh is the least time between a refresh and one forced by a
// 401. A 401 that a new token doesn't cure would otherwise cost a refresh
// on every request.
const minForcedRefresh = time.Minute

// refreshingSource hands out a token until it expires, then refreshes it,
// as oauth2's own source does. Unlike that one it gives each refresh a time
// limit, and can be told that the API refused the access token.
type refreshingSource struct {
	ctx     context.Context // carries the HTTP client, as oauth2 has it
	config  *oauth2.Config
	timeout time.Duration
	changed func(*oauth2.Token) // nil when nobody is told of a refresh
	now     func() time.Time

	// One caller at a time: many callers share one refresh, and all of them
	// wait until changed has returned.
	mu        sync.Mutex
	token     *oauth2.Token
	refreshed time.Time // of the last refresh; zero, long ago, before the first
}

func (c *Client) newRefreshingSource(ctx context.Context, token *oauth2.Token, changed func(*oauth2.Token)) *refreshingSource {
	if token == nil {
		token = &oauth2.Token{}
	}
	return &refreshingSource{ctx: ctx, config: c.oauthConfig, timeout: c.tokenRefreshTimeout, changed: changed, now: time.Now, token: token}
}

func (s *refreshingSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token.Valid() {
		return s.token, nil
	}
	if err := s.refresh(); err != nil {
		return nil, err
	}
	return s.token, nil
}

// refresh replaces the token with a new one. s.mu is held.
func (s *refreshingSource) refresh() error {
	ctx, cancel := context.WithTimeout(s.ctx, s.timeout)
	defer cancel()
	// A token holding only the refresh token is refreshed by its source at
	// once, and the source keeps the refresh token if Intuit sends none.
	token, err := s.config.TokenSource(ctx, &oauth2.Token{RefreshToken: s.token.RefreshToken}).Token()
	if err != nil {
		return markRefused(err)
	}
	s.token, s.refreshed = token, s.now()
	if s.changed != nil {
		s.changed(token)
	}
	return nil
}

// Rejected is told that the API answered 401 to accessToken. It reports
// whether there is now another token to send the request with: one that a
// refresh for another request brought meanwhile, or one refreshed here. A
// refresh Intuit refuses is ErrTokenRefused.
func (s *refreshingSource) Rejected(accessToken string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token.AccessToken != accessToken {
		return s.token.Valid(), nil
	}
	if s.now().Sub(s.refreshed) < minForcedRefresh {
		return false, nil
	}
	if err := s.refresh(); err != nil {
		return false, err
	}
	return true, nil
}
