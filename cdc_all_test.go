package quickbooks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// cdcChange is one changed object a cdcCompany holds.
type cdcChange struct {
	id string
	at time.Time
}

// cdcCompany answers change data capture the way the paging in
// ChangeDataCaptureAll takes QuickBooks to: for each entity asked for, the
// objects changed at or after changedSince, oldest change first, and no
// more than CDCMaxResults of them.
type cdcCompany struct {
	mu      sync.Mutex
	changes map[EntityName][]cdcChange
	asked   []string // the entities parameter of each request
	status  int      // if set, every request is answered with it
}

func (c *cdcCompany) serve(t *testing.T) *CompanyClient {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		entities := r.URL.Query().Get("entities")
		c.asked = append(c.asked, entities)
		if len(c.asked) > 50 { // a loop that never ends fails a test instead of hanging it
			http.Error(w, "asked too many times", http.StatusTooManyRequests)
			return
		}
		if c.status != 0 {
			http.Error(w, `{"Fault":{"Error":[{"Message":"boom","code":"500"}],"type":"SERVICE"}}`, c.status)
			return
		}
		since, err := time.Parse(time.RFC3339, r.URL.Query().Get("changedSince"))
		require.NoError(t, err)

		var answers []map[string]any
		for _, name := range strings.Split(entities, ",") {
			if name == "" { // after the comma that follows a single entity
				continue
			}
			var objects []map[string]any
			for _, ch := range c.changes[EntityName(name)] {
				if !ch.at.Before(since) && len(objects) < CDCMaxResults {
					objects = append(objects, map[string]any{
						"Id": ch.id, "MetaData": map[string]any{"LastUpdatedTime": ch.at.Format(time.RFC3339)},
					})
				}
			}
			answer := map[string]any{}
			if len(objects) > 0 {
				answer[name] = objects
				answer["startPosition"], answer["maxResults"] = 1, len(objects)
			}
			answers = append(answers, answer)
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"CDCResponse": []any{map[string]any{"QueryResponse": answers}},
			"time":        "2026-12-06T13:00:00.000-08:00",
		}))
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(WithHTTPClient(server.Client()), WithBaseURL(server.URL+"/v3/company"), WithNoRateLimiting())
	require.NoError(t, err)
	return client.Company("123", oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
}

var cdcT0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// spread is n changes of one entity, one a second from cdcT0, oldest first.
func spread(prefix string, n int) []cdcChange {
	out := make([]cdcChange, n)
	for i := range out {
		out[i] = cdcChange{fmt.Sprintf("%s%d", prefix, i), cdcT0.Add(time.Duration(i) * time.Second)}
	}
	return out
}

// ids is the distinct ids of one entity in resp, sorted.
func ids(t *testing.T, resp *CDCResponse, name EntityName) []string {
	t.Helper()
	found, err := ExtractCDCEntities[struct {
		ID string `json:"Id"`
	}](resp, name)
	require.NoError(t, err)
	seen := map[string]bool{}
	for _, f := range found {
		seen[f.ID] = true
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func wantIDs(prefix string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%d", prefix, i)
	}
	sort.Strings(out)
	return out
}

func TestChangeDataCaptureAllAsksOnceWhenNothingIsFull(t *testing.T) {
	company := &cdcCompany{changes: map[EntityName][]cdcChange{
		EntityCustomer: spread("c", 3), EntityInvoice: spread("i", 2),
	}}
	resp, paged, err := company.serve(t).ChangeDataCaptureAll(context.Background(), cdcT0, []EntityName{EntityCustomer, EntityInvoice})
	require.NoError(t, err)
	assert.Empty(t, paged)
	assert.Equal(t, []string{"Customer,Invoice"}, company.asked)
	assert.Equal(t, wantIDs("c", 3), ids(t, resp, EntityCustomer))
	assert.Equal(t, wantIDs("i", 2), ids(t, resp, EntityInvoice))
	assert.NotEmpty(t, resp.Time)
}

func TestChangeDataCaptureAllAsksAgainForAFullEntity(t *testing.T) {
	company := &cdcCompany{changes: map[EntityName][]cdcChange{
		EntityCustomer: spread("c", 2500), EntityInvoice: spread("i", 3),
	}}
	resp, paged, err := company.serve(t).ChangeDataCaptureAll(context.Background(), cdcT0, []EntityName{EntityCustomer, EntityInvoice})
	require.NoError(t, err)
	assert.Equal(t, []EntityName{EntityCustomer}, paged)
	assert.NotEmpty(t, resp.Time, "the joined response keeps the first answer's time")
	assert.Equal(t, wantIDs("c", 2500), ids(t, resp, EntityCustomer))
	assert.Equal(t, wantIDs("i", 3), ids(t, resp, EntityInvoice))
	// Together first; then each alone, the full one until an answer isn't
	// full: 1000, 1000 (from the 1000th, which comes again), and the rest.
	assert.Equal(t, []string{"Customer,Invoice", "Customer,", "Customer,", "Customer,", "Invoice,"}, company.asked)
}

// Whether the limit is for each entity or for the whole answer isn't
// documented. A whole answer that reaches it is asked for again an entity
// at a time, which is right under either reading.
func TestChangeDataCaptureAllSplitsAnAnswerThatIsFullInTotal(t *testing.T) {
	company := &cdcCompany{changes: map[EntityName][]cdcChange{
		EntityCustomer: spread("c", 600), EntityInvoice: spread("i", 600),
	}}
	resp, paged, err := company.serve(t).ChangeDataCaptureAll(context.Background(), cdcT0, []EntityName{EntityCustomer, EntityInvoice})
	require.NoError(t, err)
	assert.Empty(t, paged, "no single entity was full")
	assert.Equal(t, []string{"Customer,Invoice", "Customer,", "Invoice,"}, company.asked)
	assert.Equal(t, wantIDs("c", 600), ids(t, resp, EntityCustomer))
	assert.Equal(t, wantIDs("i", 600), ids(t, resp, EntityInvoice))
}

// A thousand objects changed in one second can't be asked past.
func TestChangeDataCaptureAllFailsWhenItCannotAdvance(t *testing.T) {
	same := make([]cdcChange, 1500)
	for i := range same {
		same[i] = cdcChange{fmt.Sprintf("c%d", i), cdcT0.Add(time.Hour)}
	}
	company := &cdcCompany{changes: map[EntityName][]cdcChange{EntityCustomer: same}}
	_, _, err := company.serve(t).ChangeDataCaptureAll(context.Background(), cdcT0, []EntityName{EntityCustomer})
	require.ErrorIs(t, err, ErrCDCCannotAdvance)
	assert.Contains(t, err.Error(), "Customer")
	assert.LessOrEqual(t, len(company.asked), 3, "it must give up, not ask for ever")
}

func TestChangeDataCaptureAllPassesAFailureOn(t *testing.T) {
	company := &cdcCompany{status: http.StatusInternalServerError}
	_, _, err := company.serve(t).ChangeDataCaptureAll(context.Background(), cdcT0, []EntityName{EntityCustomer})
	require.Error(t, err)
}

func TestChangeDataCaptureAllWithNoEntities(t *testing.T) {
	company := &cdcCompany{}
	_, _, err := company.serve(t).ChangeDataCaptureAll(context.Background(), cdcT0, nil)
	require.Error(t, err)
	assert.Empty(t, company.asked)
}
