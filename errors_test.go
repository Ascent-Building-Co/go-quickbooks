package quickbooks

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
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
