package quickbooks

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

var (
	ErrOAuthConfigNotSet = errors.New("oauth config is not configured")
	ErrRealmIDRequired   = errors.New("realm id is required")
	ErrTokenSourceNil    = errors.New("token source is required")
)

// Kinds of fault a caller may want to act on. Match them with errors.Is
// against any error this package returns; the *APIError is still reachable
// with errors.As.
var (
	// ErrNotFound: QuickBooks has no such object.
	ErrNotFound = errors.New("quickbooks: object not found")
	// ErrStaleObject: the SyncToken sent is no longer the object's. It
	// changed after it was read, and nothing was written.
	ErrStaleObject = errors.New("quickbooks: stale object")
	// ErrRefused: QuickBooks refused what the request asked for, and will
	// again however often it is sent. It is true only for fault codes
	// known to mean that; an unknown code is no kind.
	ErrRefused = errors.New("quickbooks: request refused")
	// ErrUnauthorized: QuickBooks rejected the credentials. A new consent
	// is needed. ErrTokenRefused says when it was the refresh token.
	ErrUnauthorized = errors.New("quickbooks: unauthorized")
)

// Fault codes QuickBooks returns, as FaultError.Code.
const (
	// CodeObjectNotFound is "Object Not Found".
	CodeObjectNotFound = "610"
	// CodeInvalidProperty is "Request has invalid or unsupported property".
	CodeInvalidProperty = "2010"
	// CodeInvalidLength is "String length specified does not match the
	// supported length", answered with status 400 (seen 2026-12-05 for a
	// CompanyName of 102 characters).
	CodeInvalidLength = "2050"
	// CodeDuplicateName is "Duplicate Name Exists Error", answered with
	// status 400 (seen 2026-12-07 for a customer created with a
	// DisplayName another customer has).
	CodeDuplicateName = "6240"
	// CodeBusinessValidation is "A business validation error has occurred
	// while processing your request", answered with status 400 (seen
	// 2026-12-09 for a sparse update of an inactive customer: "You cannot
	// modify a list element that has been deleted"). The detail says which
	// rule; none is met by sending the request again.
	CodeBusinessValidation = "6000"
	// CodeHasDependents is answered with status 400 for making inactive a
	// customer that has an active sub-customer (seen 2026-12-09: "You
	// can't make this customer inactive because it has sub customers").
	CodeHasDependents = "800"
	// CodeNoLines is "You must fill out at least one split line",
	// answered with status 400 for a transaction sent with no line (seen
	// 2026-12-10 for a sparse update of an invoice with an empty Line).
	CodeNoLines = "2250"
	// CodeAmountMismatch is "Amount is not equal to UnitPrice * Qty",
	// answered with status 400 for a line whose amount is not its
	// quantity times its rate (seen 2026-12-10 for a sparse update of an
	// invoice).
	CodeAmountMismatch = "6070"
	// CodeInvalidReference is "Invalid Reference Id", answered with
	// status 400 for a reference to something that can't be used there
	// (seen 2026-12-11 for an invoice line whose item is a category: "An
	// item in this transaction is set up as a category instead of a
	// product or service").
	CodeInvalidReference = "2500"
	// CodePeriodClosed is "The account period has closed", answered with
	// status 400 for a change to a transaction dated before the company's
	// book closing date (seen 2026-12-15 for a sparse update of an
	// invoice: "Txn Date=07/23/2026 is before book closing date=
	// 08/01/2026"). It is refused until the books are opened in
	// QuickBooks.
	CodePeriodClosed = "6200"
	// CodeInvalidUpload is "Invalid Uploaded File", answered with status
	// 200 in place of the attachable for an upload whose file QuickBooks
	// won't take (seen 2026-12-16 for a PDF whose part of the request
	// said it was application/octet-stream: "The uploaded filename or
	// file extension is invalid").
	CodeInvalidUpload = "6041"
	// CodeStaleObject is "Stale Object Error", answered with status 400.
	CodeStaleObject = "5010"
)

type Fault struct {
	Error []FaultError `json:"Error" xml:"Error"`
	Type  string       `json:"type" xml:"type,attr"`
}

// text is the error for a person to read: its detail, or failing that its
// message, followed by its code and element.
func (e FaultError) text() string {
	text := e.Detail
	if text == "" {
		text = e.Message
	}
	if text == "" {
		if e.Code == "" {
			return ""
		}
		return "error code " + e.Code
	}
	var about []string
	if e.Code != "" {
		about = append(about, "code "+e.Code)
	}
	if e.Element != "" {
		about = append(about, "element "+e.Element)
	}
	if len(about) == 0 {
		return text
	}
	return text + " (" + strings.Join(about, ", ") + ")"
}

// HasCode reports whether any error in the fault has the code.
func (f Fault) HasCode(code string) bool {
	for _, e := range f.Error {
		if e.Code == code {
			return true
		}
	}
	return false
}

type FaultError struct {
	Message string `json:"Message" xml:"Message"`
	Detail  string `json:"Detail" xml:"Detail"`
	Code    string `json:"code" xml:"code,attr"`
	Element string `json:"element" xml:"element,attr"`
}

type Failure struct {
	Fault Fault  `json:"Fault" xml:"Fault"`
	Time  string `json:"time" xml:"time,attr"`
}

func (f *Failure) HasErrors() bool {
	return f != nil && len(f.Fault.Error) > 0
}

// APIError is returned when the QBO API responds with a non-2xx status. It
// carries the HTTP status code, the raw response body, and — when the API
// returns a structured Intuit fault — a parsed Failure. Use errors.As to
// inspect it from wrapped errors.
//
// IntuitTID is the Intuit transaction ID from the response headers, useful
// for support requests.
type APIError struct {
	StatusCode int
	Body       string
	Failure    *Failure
	Headers    http.Header
	IntuitTID  string
}

// HasCode reports whether any error in the response's fault has the code.
func (e *APIError) HasCode(code string) bool {
	return e != nil && e.Failure != nil && e.Failure.Fault.HasCode(code)
}

// refusalCodes are the fault codes that mean the request will never be
// accepted as it is. A code is added once it has been seen to mean that.
var refusalCodes = []string{CodeInvalidLength, CodeDuplicateName, CodeBusinessValidation, CodeHasDependents, CodeNoLines, CodeAmountMismatch, CodeInvalidReference, CodePeriodClosed, CodeInvalidUpload}

// Is makes errors.Is true for the kinds of fault above when the response
// means them.
func (e *APIError) Is(target error) bool {
	switch target {
	case ErrStaleObject:
		return e.HasCode(CodeStaleObject)
	case ErrNotFound:
		return e.HasCode(CodeObjectNotFound)
	case ErrRefused:
		// A stale or missing object is its own kind: sent again after a
		// fresh read, the same request may be accepted.
		if e.HasCode(CodeStaleObject) || e.HasCode(CodeObjectNotFound) {
			return false
		}
		return slices.ContainsFunc(refusalCodes, e.HasCode)
	case ErrUnauthorized:
		return e != nil && e.StatusCode == http.StatusUnauthorized
	}
	return false
}

// ErrTokenRefused: Intuit refused the refresh token (invalid_grant). It has
// been revoked or has expired, and only a new consent gives another. An
// error that is ErrTokenRefused is ErrUnauthorized too; a 401 from the API
// is ErrUnauthorized alone.
var ErrTokenRefused = errors.New("quickbooks: refresh token refused")

// refusedError marks a failed token fetch as a refused refresh token. It
// is both ErrTokenRefused and ErrUnauthorized, and unwraps to what the
// authorization server answered.
type refusedError struct{ err error }

func (e *refusedError) Error() string { return ErrTokenRefused.Error() + ": " + e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }
func (e *refusedError) Is(target error) bool {
	return target == ErrTokenRefused || target == ErrUnauthorized
}

// markRefused returns err marked as a refused refresh token if the
// authorization server called the grant invalid, and err as it is
// otherwise. An error already marked is not marked again.
func markRefused(err error) error {
	if errors.Is(err, ErrTokenRefused) {
		return err
	}
	if retrieve, ok := errors.AsType[*oauth2.RetrieveError](err); ok && retrieve.ErrorCode == "invalid_grant" {
		return &refusedError{err: err}
	}
	return err
}

// ErrTokenInvalid: Intuit's revocation endpoint answered that the token is
// not valid (400, invalid_token). It was already revoked or has expired, or
// was never this app's: there is nothing for this app to revoke. An error
// that is ErrTokenInvalid is still the *APIError the endpoint's answer made.
var ErrTokenInvalid = errors.New("quickbooks: the token is not valid")

// invalidTokenError marks a revocation endpoint's answer as ErrTokenInvalid.
type invalidTokenError struct{ api *APIError }

func (e *invalidTokenError) Error() string        { return ErrTokenInvalid.Error() + ": " + e.api.Error() }
func (e *invalidTokenError) Unwrap() error        { return e.api }
func (e *invalidTokenError) Is(target error) bool { return target == ErrTokenInvalid }

// tokenError wraps a failure to fetch an access token. A grant the
// authorization server calls invalid has been revoked or has expired, and
// is ErrTokenRefused and ErrUnauthorized.
func tokenError(err error) error {
	return fmt.Errorf("failed to fetch access token: %w", markRefused(err))
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}

	text := fmt.Sprintf("quickbooks API error: status %d", e.StatusCode)

	if messages := e.messages(); len(messages) > 0 {
		text = fmt.Sprintf("%s: %s", text, strings.Join(messages, "; "))
	} else if e.Body != "" {
		text = fmt.Sprintf("%s: %s", text, e.Body)
	}

	if e.IntuitTID != "" {
		text = fmt.Sprintf("%s (intuit_tid %s)", text, e.IntuitTID)
	}

	return text
}

func (e *APIError) messages() []string {
	if e == nil || e.Failure == nil {
		return nil
	}

	messages := make([]string, 0, len(e.Failure.Fault.Error))
	for _, item := range e.Failure.Fault.Error {
		if text := item.text(); text != "" {
			messages = append(messages, text)
		}
	}

	return messages
}

// RateLimitError is returned when the QBO API responds with HTTP 429. It
// embeds APIError and adds realm, request ID, and Retry-After header for
// diagnostics. Use errors.As to distinguish it from other APIErrors.
type RateLimitError struct {
	APIError
	RealmID    string
	RequestID  string
	RetryAfter string
}

// Delay is how long the Retry-After header asks a caller to wait, counted
// from now: the header holds a number of seconds or a date. ok is false
// when the API sent none, or one that can't be read. A date already past
// is no wait.
func (e RateLimitError) Delay(now time.Time) (wait time.Duration, ok bool) {
	header := strings.TrimSpace(e.RetryAfter)
	if header == "" {
		return 0, false
	}
	if seconds, err := strconv.Atoi(header); err == nil {
		if seconds < 0 {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	at, err := http.ParseTime(header)
	if err != nil {
		return 0, false
	}
	return max(at.Sub(now), 0), true
}

func (e RateLimitError) Error() string {
	parts := []string{fmt.Sprintf("rate limit error: status %d", e.StatusCode)}
	if messages := e.messages(); len(messages) > 0 {
		parts = append(parts, strings.Join(messages, "; "))
	}
	if e.RealmID != "" {
		parts = append(parts, "realm "+e.RealmID)
	}
	if e.RequestID != "" {
		parts = append(parts, "request id "+e.RequestID)
	}
	if e.RetryAfter != "" {
		parts = append(parts, "retry after "+e.RetryAfter)
	}
	if e.IntuitTID != "" {
		parts = append(parts, "intuit_tid "+e.IntuitTID)
	}
	return strings.Join(parts, ", ")
}

func readResponseBody(resp *http.Response) ([]byte, error) {
	reader, err := responseReader(resp)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}

	return body, nil
}

func newAPIError(statusCode int, headers http.Header, body []byte) *APIError {
	bodyText := strings.TrimSpace(string(body))

	err := &APIError{
		StatusCode: statusCode,
		Body:       bodyText,
		Headers:    cloneHeader(headers),
		IntuitTID:  headers.Get("intuit_tid"),
	}

	if failure := parseFailureBody(body); failure != nil {
		err.Failure = failure
	}

	return err
}

// parseFailureBody parses the fault in body: a fault that is the body
// itself, or else the faults of a batch response's items, flattened into one.
func parseFailureBody(body []byte) *Failure {
	return parseFailure(body, true)
}

// parseBodyFault parses a fault that is body itself, ignoring the faults of
// a batch response's items.
func parseBodyFault(body []byte) *Failure {
	return parseFailure(body, false)
}

func parseFailure(body []byte, batchItems bool) *Failure {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil
	}

	if failure := parseJSONFailure(body, batchItems); failure != nil {
		return failure
	}

	if failure := parseXMLFailure(body, batchItems); failure != nil {
		return failure
	}

	return nil
}

func parseJSONFailure(body []byte, batchItems bool) *Failure {
	var failure Failure
	if err := json.Unmarshal(body, &failure); err == nil && failure.HasErrors() {
		return &failure
	}
	if !batchItems {
		return nil
	}

	var batch struct {
		Time              string `json:"time"`
		BatchItemResponse []struct {
			Fault Fault `json:"Fault"`
		} `json:"BatchItemResponse"`
		BatchItemResp []struct {
			Fault Fault `json:"Fault"`
		} `json:"BatchItemResp"`
	}
	if err := json.Unmarshal(body, &batch); err != nil {
		return nil
	}

	faults := make([]Fault, 0, len(batch.BatchItemResponse)+len(batch.BatchItemResp))
	for _, item := range batch.BatchItemResponse {
		faults = append(faults, item.Fault)
	}
	for _, item := range batch.BatchItemResp {
		faults = append(faults, item.Fault)
	}

	if failure := flattenBatchFailure(batch.Time, faults); failure != nil {
		return failure
	}

	return nil
}

func parseXMLFailure(body []byte, batchItems bool) *Failure {
	var failure Failure
	if err := xml.Unmarshal(body, &failure); err == nil && failure.HasErrors() {
		return &failure
	}

	var batch struct {
		XMLName           xml.Name `xml:"IntuitResponse"`
		Time              string   `xml:"time,attr"`
		BatchItemResponse []struct {
			Fault Fault `xml:"Fault"`
		} `xml:"BatchItemResponse"`
		BatchItemResp []struct {
			Fault Fault `xml:"Fault"`
		} `xml:"BatchItemResp"`
	}
	if err := xml.Unmarshal(body, &batch); batchItems && err == nil {
		faults := make([]Fault, 0, len(batch.BatchItemResponse)+len(batch.BatchItemResp))
		for _, item := range batch.BatchItemResponse {
			faults = append(faults, item.Fault)
		}
		for _, item := range batch.BatchItemResp {
			faults = append(faults, item.Fault)
		}

		if failure := flattenBatchFailure(batch.Time, faults); failure != nil {
			return failure
		}
	}

	var fault Fault
	if err := xml.Unmarshal(body, &fault); err == nil && len(fault.Error) > 0 {
		return &Failure{Fault: fault}
	}

	return nil
}

func flattenBatchFailure(time string, faults []Fault) *Failure {
	combined := Failure{Time: time}
	for _, fault := range faults {
		if len(fault.Error) == 0 {
			continue
		}
		if combined.Fault.Type == "" {
			combined.Fault.Type = fault.Type
		}
		combined.Fault.Error = append(combined.Fault.Error, fault.Error...)
	}

	if !combined.HasErrors() {
		return nil
	}

	return &combined
}

func cloneHeader(header http.Header) http.Header {
	if header == nil {
		return nil
	}

	clone := make(http.Header, len(header))
	for key, values := range header {
		clone[key] = append([]string(nil), values...)
	}

	return clone
}
