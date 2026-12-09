# go-quickbooks

A Go client for the [QuickBooks Online v3 API](https://developer.intuit.com/app/developer/qbo/docs/api/accounting/most-commonly-used/account) at minor version 75.

## Installation

```sh
go get github.com/tommyhedley/go-quickbooks
```

## Quick start

```go
import quickbooks "github.com/tommyhedley/go-quickbooks"

// 1. Build the client once for your application.
client, err := quickbooks.NewClient(
    quickbooks.WithOAuthConfig(
        "clientID", "clientSecret",
        "https://your-app.example/callback",
        "", "",                          // empty = use production defaults
        quickbooks.AccountingScope,
    ),
)

// 2. Complete the OAuth flow (see below), then create a token source.
tokenSource, err := client.TokenSource(ctx, token)

// 3. Scope to a company and start calling the API.
company := client.Company(realmID, tokenSource)

invoices, err := company.Invoices().List(ctx)
invoice, err  := company.Invoices().Get(ctx, "42")
```

## OAuth flow

QuickBooks uses OAuth 2.0. The typical server-side flow:

```go
// Step 1 — redirect the user to Intuit to authorise your app.
authURL, err := client.AuthCodeURL("random-state-value")
http.Redirect(w, r, authURL, http.StatusFound)

// Step 2 — handle the callback and exchange the code for a token.
token, err := client.Exchange(ctx, r.URL.Query().Get("code"))

// Step 3 — persist the token, then create a reusing token source.
// The source refreshes the access token when it expires, or is refused.
tokenSource, err := client.TokenSource(ctx, token)

// Step 4 — extract the realmID from the callback query parameter.
realmID := r.URL.Query().Get("realmId")
company  := client.Company(realmID, tokenSource)
```

`TokenSource` refreshes the access token when it expires. If the refresh token has expired or been revoked, calls through `company` return an error that is `ErrTokenRefused`.

Two things it does that `oauth2.Config.TokenSource` doesn't:

- **A 401 leads to a refresh.** Intuit refuses a revoked access token at once, long before it expires. When the API answers 401, the token is refreshed and the request sent once more. For a revoked connection the refresh is refused, so the first request after the revoke fails as `ErrTokenRefused`, not an hour later. A 401 that a new token doesn't cure is `ErrUnauthorized`, and a token is not refreshed for a 401 within a minute of its last refresh. A request whose body can't be read twice (an upload from a stream) is not sent again, though the token is still refreshed.
- **A refresh has a time limit,** 30 seconds unless `WithTokenRefreshTimeout` sets another. A refresh that runs out of time fails like any request, and is not `ErrTokenRefused`.

A token source of your own, passed to `Company`, is used as it is: a 401 is returned as `ErrUnauthorized`.

That includes one that wraps the source `TokenSource` gave you, which hides the refresh from the client. To keep it, give the wrapper a `Rejected` method that passes the call on (`TokenRejecter`):

```go
func (w wrapper) Rejected(accessToken string) (bool, error) {
    return w.TokenSource.(quickbooks.TokenRejecter).Rejected(accessToken)
}
```

### Keeping a token

Intuit can replace the refresh token at any refresh, and the one before it stops working 24 hours later. A program that stores its token must store each new one. `WatchedTokenSource` is `TokenSource` with a function that is given every refreshed token before it is used:

```go
tokenSource, err := client.WatchedTokenSource(ctx, token, func(t *oauth2.Token) {
    save(t.RefreshToken) // the one that goes on working, changed or not
})
```

To bring a stored token back, pass `&oauth2.Token{RefreshToken: stored}`: the first request refreshes it. The function is called from whichever request caused the refresh, one call at a time.

### Revoking a token

```go
err := client.Revoke(ctx, quickbooks.DiscoveryEndpointProduction, refreshToken)
```

`Revoke` ends a token at Intuit, and with a refresh token the app's connection to the company. It finds the revocation endpoint in Intuit's discovery document, and sends the token and the client secret only to an https address on intuit.com, without following a redirect. `RevokeToken` takes an endpoint the caller already has.

A token that is already revoked or has expired can't be revoked: Intuit answers 400 `invalid_token`, and the error is `ErrTokenInvalid`. For a caller that wanted the connection ended, that is usually as good as success.

The token endpoint is sent the client's id and secret as HTTP basic auth, as Intuit documents, and is asked once.

## Sandbox

```go
doc, err := quickbooks.Discovery(ctx, nil, quickbooks.DiscoveryEndpointSandbox)

client, err := quickbooks.NewClient(
    quickbooks.WithBaseURL(quickbooks.SandboxBaseURL),
    quickbooks.WithOAuthConfig(
        "clientID", "clientSecret",
        "https://your-app.example/callback",
        doc.AuthorizationEndpoint,
        doc.TokenEndpoint,
        quickbooks.AccountingScope,
    ),
)
```

## Company scoping

`CompanyClient` is lightweight — it holds only a realm ID and a token source. You can create one per request or reuse it; both are safe.

```go
// Per-request style (fine for short-lived handlers):
invoice, err := client.Company(realmID, tokenSource).Invoices().Get(ctx, id)

// Reuse style (preferred for long-lived workers):
company := client.Company(realmID, tokenSource)
invoices, _ := company.Invoices().List(ctx)
vendors,  _ := company.Vendors().List(ctx)
```

## Batch operations

Send up to 30 entity operations in a single API call:

```go
req := quickbooks.NewBatchRequest(
    company.Invoices().BatchQueryItem("q1", "SELECT * FROM Invoice WHERE TotalAmt > '100'"),
    company.Vendors().BatchCreateItem("c1", newVendor),
)

resp, err := company.Batch(ctx, req)
if resp.HasFaults() {
    // inspect resp.Faults() for per-item errors
}

invoices, err := company.Invoices().ExtractBatch(resp)
vendors,  err := company.Vendors().ExtractBatch(resp)
```

When you have more than 30 items, split them with `GroupBatchRequests`:

```go
groups := quickbooks.GroupBatchRequests(items, quickbooks.BatchMaxItems)
for _, group := range groups {
    resp, err := company.Batch(ctx, quickbooks.NewBatchRequest(group...))
    // ...
}
```

## Change Data Capture (CDC)

Fetch all changes since a given time across multiple entity types:

```go
since := time.Now().Add(-24 * time.Hour)

// Fetch changes for all CDC-eligible entities at once:
resp, err := company.ChangeDataCapture(ctx, since, quickbooks.CDCEntityNames())

// Extract typed slices from the response:
invoices, err := company.Invoices().ExtractCDC(resp)
customers, err := company.Customers().ExtractCDC(resp)

// Deleted entities are included — check the status field:
for _, inv := range invoices {
    if inv.CDCStatus() == "Deleted" {
        // handle deletion
    }
}
```

Or use the per-entity shortcut which handles the CDC call internally:

```go
invoices, err := company.Invoices().ChangeDataCapture(ctx, since)
```

An answer holds at most 1,000 objects and change data capture has no paging. For a period that may hold more, `ChangeDataCaptureAll` asks again from the latest change an answer held until one comes back that isn't full. It also returns the entities it had to do that for, because a deleted object may then be missed; its comment says why.

```go
resp, paged, err := company.ChangeDataCaptureAll(ctx, since, []quickbooks.EntityName{quickbooks.EntityCustomer, quickbooks.EntityInvoice})
```

A request for one entity is sent with a comma after its name (`entities=Customer,`). Without it QuickBooks was seen to leave inactive records out of the answer; `cdcEntityList` in `cdc.go` says what was tried.

## Rate limiting

Rate limiting is **on by default**, matching Intuit's published limits:

| Endpoint | Rate | Burst |
|----------|------|-------|
| General  | 500 req/min | 10 |
| Batch    | 40 req/min  | 5  |
| Concurrent per realm | — | 10 |

Disable for testing:

```go
client, _ := quickbooks.NewClient(quickbooks.WithNoRateLimiting())
```

Customise limits:

```go
client, _ := quickbooks.NewClient(
    quickbooks.WithRateLimitConfig(quickbooks.RateLimitConfig{
        GeneralPerMinute: 300,
        WaitTimeout:      5 * time.Second, // return error instead of blocking
    }),
)
```

## Discovery

Fetch live OAuth endpoints from Intuit's OIDC discovery document:

```go
doc, err := quickbooks.Discovery(ctx, nil, quickbooks.DiscoveryEndpointProduction)
// doc.AuthorizationEndpoint, doc.TokenEndpoint, doc.ScopesSupported, ...
```

## Error handling

All API errors are returned as `*quickbooks.APIError`. The faults a caller most often acts on are matched with `errors.Is`, with no fault code in sight:

```go
switch {
case errors.Is(err, quickbooks.ErrStaleObject):
    // the SyncToken is out of date: read the object again and retry
case errors.Is(err, quickbooks.ErrNotFound):
    // QuickBooks has no such object
case errors.Is(err, quickbooks.ErrRefused):
    // QuickBooks will never accept this request as it is
case errors.Is(err, quickbooks.ErrTokenRefused):
    // the refresh token is revoked or expired: only a new consent mends it
case errors.Is(err, quickbooks.ErrUnauthorized):
    // the credentials were rejected
}
```

`ErrRefused` is true only for the fault codes known to mean it, which so far are 2050 (a text longer than its field allows), 6240 (a name another object has), 6000 (a business validation error, such as an edit of an inactive customer) and 800 (making inactive a customer that has an active sub-customer). A fault with an unknown code is no kind. `ErrUnauthorized` is a response with status 401, or a token refresh the authorization server answered `invalid_grant`. The second is `ErrTokenRefused` as well, so it is tested for first; a 401 alone is not, since the access token may be the only thing wrong.

A `Get` of an id QuickBooks doesn't have is `ErrNotFound`. QuickBooks answers it with fault 2010, "Request has invalid or unsupported property", not the documented 610; both are recognised there.

For any other fault, `apiErr.HasCode("6190")` asks for a code, and `errors.As` gives the whole error:

```go
var apiErr *quickbooks.APIError
if errors.As(err, &apiErr) {
    log.Printf("status %d, intuit_tid %s", apiErr.StatusCode, apiErr.IntuitTID)
    if apiErr.Failure != nil {
        for _, e := range apiErr.Failure.Fault.Error {
            log.Printf("  code %s: %s", e.Code, e.Detail)
        }
    }
}

var rateErr quickbooks.RateLimitError
if errors.As(err, &rateErr) {
    log.Printf("rate limited, retry after %s", rateErr.RetryAfter)
}
```

## Supported entities

See [STATUS_MATRIX.md](STATUS_MATRIX.md) for the full list of supported entities, operations, and implementation status.
