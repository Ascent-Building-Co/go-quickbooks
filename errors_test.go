package quickbooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func faultError(codes ...string) *APIError {
	e := &APIError{StatusCode: http.StatusBadRequest, Failure: &Failure{}}
	for _, c := range codes {
		e.Failure.Fault.Error = append(e.Failure.Fault.Error, FaultError{Message: "m", Code: c})
	}
	return e
}

func TestAPIErrorIsAKindOfFault(t *testing.T) {
	stale, missing, other := faultError(CodeStaleObject), faultError(CodeObjectNotFound), faultError("6000")

	assert.ErrorIs(t, stale, ErrStaleObject)
	assert.NotErrorIs(t, stale, ErrNotFound)
	assert.ErrorIs(t, missing, ErrNotFound)
	assert.NotErrorIs(t, missing, ErrStaleObject)
	assert.NotErrorIs(t, other, ErrStaleObject)
	assert.NotErrorIs(t, other, ErrNotFound)

	// Through a caller's wrapping, and with the fault second in the list.
	assert.ErrorIs(t, fmt.Errorf("update customer 58: %w", stale), ErrStaleObject)
	assert.ErrorIs(t, faultError("6000", CodeStaleObject), ErrStaleObject)

	// An invalid property is not, by itself, a missing object: only a read
	// by id says so.
	assert.NotErrorIs(t, faultError(CodeInvalidProperty), ErrNotFound)

	// An error with no parsed fault is no kind.
	assert.NotErrorIs(t, &APIError{StatusCode: http.StatusInternalServerError, Body: "upstream"}, ErrNotFound)
	var none *APIError
	assert.False(t, none.Is(ErrNotFound))

	// The APIError is still there to inspect.
	var apiErr *APIError
	assert.True(t, errors.As(fmt.Errorf("wrapped: %w", stale), &apiErr))
	assert.Same(t, stale, apiErr)
}

func TestHasCode(t *testing.T) {
	e := faultError("2050", "2080")
	assert.True(t, e.HasCode("2050"))
	assert.True(t, e.HasCode("2080"))
	assert.False(t, e.HasCode("5010"))
	assert.False(t, (&APIError{}).HasCode("5010"))
	var none *APIError
	assert.False(t, none.HasCode("5010"))

	// A batch item's fault is asked the same way.
	assert.True(t, e.Failure.Fault.HasCode("2080"))
	assert.False(t, Fault{}.HasCode("2080"))
}

// The message names each fault's code, and its element when it has one: a
// log line is then enough to tell faults apart.
func TestAPIErrorMessageNamesTheFaultCode(t *testing.T) {
	e := &APIError{StatusCode: http.StatusBadRequest, IntuitTID: "tid-1", Failure: &Failure{Fault: Fault{Error: []FaultError{
		{Message: "Stale Object Error", Detail: "Stale Object Error : You and Craig were working on this", Code: "5010"},
		{Message: "Length exceeds limit", Detail: "Length of the field exceeds 21 chars", Code: "2050", Element: "firstname"},
		{Message: "Request has invalid or unsupported property", Code: "2010"},
		{Message: "No code here"},
		{Message: "An element and no code", Element: "postalcode"},
		{Code: "6000"},
	}}}}

	assert.Equal(t, "quickbooks API error: status 400: "+
		"Stale Object Error : You and Craig were working on this (code 5010); "+
		"Length of the field exceeds 21 chars (code 2050, element firstname); "+
		"Request has invalid or unsupported property (code 2010); "+
		"No code here; "+
		"An element and no code (element postalcode); "+
		"error code 6000"+
		" (intuit_tid tid-1)", e.Error())
}

func TestRateLimitErrorMessageNamesTheFaultCode(t *testing.T) {
	e := RateLimitError{APIError: *faultError("3001"), RetryAfter: "60"}
	e.StatusCode = http.StatusTooManyRequests

	assert.Equal(t, "rate limit error: status 429, m (code 3001), retry after 60", e.Error())
}

func TestRefusedFaults(t *testing.T) {
	assert.ErrorIs(t, faultError(CodeInvalidLength), ErrRefused)
	assert.ErrorIs(t, fmt.Errorf("update customer 11: %w", faultError("6190", CodeInvalidLength)), ErrRefused)
	assert.ErrorIs(t, faultError(CodeDuplicateName), ErrRefused)
	assert.ErrorIs(t, faultError(CodeBusinessValidation), ErrRefused)
	assert.ErrorIs(t, faultError(CodeHasDependents), ErrRefused)
	assert.ErrorIs(t, faultError(CodeNoLines), ErrRefused)
	assert.ErrorIs(t, faultError(CodeAmountMismatch), ErrRefused)
	assert.ErrorIs(t, faultError(CodeInvalidReference), ErrRefused)
	assert.ErrorIs(t, faultError(CodePeriodClosed), ErrRefused)

	// A stale or missing object is its own kind, whatever else is said.
	assert.NotErrorIs(t, faultError(CodeStaleObject), ErrRefused)
	assert.NotErrorIs(t, faultError(CodeObjectNotFound), ErrRefused)
	assert.NotErrorIs(t, faultError(CodeInvalidLength, CodeStaleObject), ErrRefused)
	assert.NotErrorIs(t, faultError(CodeInvalidLength, CodeObjectNotFound), ErrRefused)

	// A code not known to be a refusal is no kind: a read of a missing id
	// answers 2010, and 6000 covers many things.
	assert.NotErrorIs(t, faultError(CodeInvalidProperty), ErrRefused)
	assert.NotErrorIs(t, faultError("6190"), ErrRefused)
	assert.NotErrorIs(t, &APIError{StatusCode: http.StatusBadRequest, Body: "no fault"}, ErrRefused)
	var none *APIError
	assert.False(t, none.Is(ErrRefused))
}

func TestUnauthorized(t *testing.T) {
	assert.ErrorIs(t, &APIError{StatusCode: http.StatusUnauthorized}, ErrUnauthorized)
	assert.ErrorIs(t, fmt.Errorf("get customer 11: %w", &APIError{StatusCode: http.StatusUnauthorized}), ErrUnauthorized)
	assert.NotErrorIs(t, &APIError{StatusCode: http.StatusForbidden}, ErrUnauthorized)
	assert.NotErrorIs(t, faultError(CodeInvalidLength), ErrUnauthorized)
	var none *APIError
	assert.False(t, none.Is(ErrUnauthorized))
}

// A refresh token that is revoked or expired fails the token fetch with
// invalid_grant. Nothing but a new consent mends it.
func TestTokenErrorIsUnauthorizedForAnInvalidGrant(t *testing.T) {
	revoked := &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
	err := tokenError(fmt.Errorf("oauth2: %w", revoked))
	assert.ErrorIs(t, err, ErrUnauthorized)
	var got *oauth2.RetrieveError
	assert.True(t, errors.As(err, &got))
	assert.Same(t, revoked, got)

	assert.NotErrorIs(t, tokenError(&oauth2.RetrieveError{ErrorCode: "invalid_client"}), ErrUnauthorized)
	plain := errors.New("dial tcp: timeout")
	assert.NotErrorIs(t, tokenError(plain), ErrUnauthorized)
	assert.ErrorIs(t, tokenError(plain), plain)
}

// The token fetch of a request is where a revoked grant shows.
func TestARequestWithARevokedGrantIsUnauthorized(t *testing.T) {
	client, err := NewClient(WithBaseURL("http://127.0.0.1:1/v3/company"), WithNoRateLimiting())
	assert.NoError(t, err)
	company := client.Company("123", failingTokens{&oauth2.RetrieveError{ErrorCode: "invalid_grant"}})
	_, err = company.Customers().Get(context.Background(), "11")
	assert.ErrorIs(t, err, ErrUnauthorized)
}

type failingTokens struct{ err error }

func (f failingTokens) Token() (*oauth2.Token, error) { return nil, f.err }

// A refused refresh has a name of its own, and is still ErrUnauthorized. A
// 401 from the API is ErrUnauthorized and not a refused refresh: the access
// token may only have been revoked, or the request sent to the wrong company.
func TestTokenRefused(t *testing.T) {
	revoked := &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
	err := tokenError(fmt.Errorf("oauth2: %w", revoked))
	assert.ErrorIs(t, err, ErrTokenRefused)
	assert.ErrorIs(t, err, ErrUnauthorized)
	var got *oauth2.RetrieveError
	require.True(t, errors.As(err, &got))
	assert.Same(t, revoked, got)

	// Marked once, however often it is wrapped on the way.
	again := tokenError(err)
	assert.ErrorIs(t, again, ErrTokenRefused)
	assert.Equal(t, 1, countOf(again.Error(), ErrTokenRefused.Error()), again.Error())

	for name, other := range map[string]error{
		"another oauth error": &oauth2.RetrieveError{ErrorCode: "invalid_client"},
		"a network error":     errors.New("dial tcp: timeout"),
	} {
		assert.NotErrorIs(t, tokenError(other), ErrTokenRefused, name)
		assert.NotErrorIs(t, tokenError(other), ErrUnauthorized, name)
		assert.ErrorIs(t, tokenError(other), other, name)
	}
	assert.NotErrorIs(t, &APIError{StatusCode: http.StatusUnauthorized}, ErrTokenRefused)
	assert.NotErrorIs(t, ErrUnauthorized, ErrTokenRefused)
}

func countOf(s, sub string) int {
	n := 0
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			n++
		}
	}
	return n
}

// Retry-After is seconds or a date; Delay gives either as a wait from now.
func TestRateLimitErrorDelay(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		header string
		want   time.Duration
		ok     bool
	}{
		"seconds":          {"60", time.Minute, true},
		"seconds, spaced":  {" 5 ", 5 * time.Second, true},
		"no wait":          {"0", 0, true},
		"a date":           {"Mon, 14 Dec 2026 12:01:30 GMT", 90 * time.Second, true},
		"a date gone by":   {"Mon, 14 Dec 2026 11:00:00 GMT", 0, true},
		"negative seconds": {"-3", 0, false},
		"not said":         {"", 0, false},
		"unreadable":       {"soon", 0, false},
	} {
		got, ok := RateLimitError{RetryAfter: tc.header}.Delay(now)
		assert.Equal(t, tc.want, got, name)
		assert.Equal(t, tc.ok, ok, name)
	}
}
