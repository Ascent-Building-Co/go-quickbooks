package quickbooks

import (
	"context"
	"errors"
	"sync"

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
// ErrTokenRefused. Requires WithOAuthConfig.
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
	return &watchedTokenSource{
		source:  c.oauthConfig.TokenSource(ctx, token),
		last:    token.AccessToken,
		changed: changed,
	}, nil
}

// watchedTokenSource reports each token its source refreshes.
type watchedTokenSource struct {
	mu      sync.Mutex
	source  oauth2.TokenSource // reuses a token until it expires
	last    string             // the access token last handed out
	changed func(*oauth2.Token)
}

func (w *watchedTokenSource) Token() (*oauth2.Token, error) {
	// One caller at a time: the source would refresh once for many callers
	// anyway, and this way all of them wait until changed has returned.
	w.mu.Lock()
	defer w.mu.Unlock()
	token, err := w.source.Token()
	if err != nil {
		return nil, markRefused(err)
	}
	// Every refresh gives a new access token, so a new one is a refresh.
	if token.AccessToken != w.last {
		w.changed(token)
		w.last = token.AccessToken
	}
	return token, nil
}
