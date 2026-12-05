package quickbooks

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// faultServer answers every request with status 400 and one fault with the
// given code, and records the paths requested.
func faultServer(t *testing.T, code string) (*CompanyClient, *[]string) {
	t.Helper()
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, err := io.WriteString(w, `{"Fault":{"Error":[{"Message":"a fault","code":"`+code+`"}],"type":"ValidationFault"}}`)
		require.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(WithHTTPClient(server.Client()), WithBaseURL(server.URL+"/v3/company"), WithNoRateLimiting())
	require.NoError(t, err)
	return client.Company("123", oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"})), &paths
}

// The sandbox answers a read of an id no customer has with fault 2010,
// "Request has invalid or unsupported property", not the documented 610
// (seen 2026-12-05). A read by id sends nothing but the id, so on every
// type's Get that fault is ErrNotFound.
func TestGetByIDOfAMissingObjectIsNotFound(t *testing.T) {
	ctx := context.Background()
	gets := []struct {
		path string
		get  func(c *CompanyClient) error
	}{
		{"account", func(c *CompanyClient) error { _, err := c.Accounts().Get(ctx, "77"); return err }},
		{"attachable", func(c *CompanyClient) error { _, err := c.Attachables().Get(ctx, "77"); return err }},
		{"billpayment", func(c *CompanyClient) error { _, err := c.BillPayments().Get(ctx, "77"); return err }},
		{"bill", func(c *CompanyClient) error { _, err := c.Bills().Get(ctx, "77"); return err }},
		{"class", func(c *CompanyClient) error { _, err := c.Classes().Get(ctx, "77"); return err }},
		{"companycurrency", func(c *CompanyClient) error { _, err := c.CompanyCurrencies().Get(ctx, "77"); return err }},
		{"creditmemo", func(c *CompanyClient) error { _, err := c.CreditMemos().Get(ctx, "77"); return err }},
		{"customer", func(c *CompanyClient) error { _, err := c.Customers().Get(ctx, "77"); return err }},
		{"customertype", func(c *CompanyClient) error { _, err := c.CustomerTypes().Get(ctx, "77"); return err }},
		{"department", func(c *CompanyClient) error { _, err := c.Departments().Get(ctx, "77"); return err }},
		{"deposit", func(c *CompanyClient) error { _, err := c.Deposits().Get(ctx, "77"); return err }},
		{"employee", func(c *CompanyClient) error { _, err := c.Employees().Get(ctx, "77"); return err }},
		{"estimate", func(c *CompanyClient) error { _, err := c.Estimates().Get(ctx, "77"); return err }},
		{"inventoryadjustment", func(c *CompanyClient) error { _, err := c.InventoryAdjustments().Get(ctx, "77"); return err }},
		{"invoice", func(c *CompanyClient) error { _, err := c.Invoices().Get(ctx, "77"); return err }},
		{"item", func(c *CompanyClient) error { _, err := c.Items().Get(ctx, "77"); return err }},
		{"journalentry", func(c *CompanyClient) error { _, err := c.JournalEntries().Get(ctx, "77"); return err }},
		{"payment", func(c *CompanyClient) error { _, err := c.Payments().Get(ctx, "77"); return err }},
		{"paymentmethod", func(c *CompanyClient) error { _, err := c.PaymentMethods().Get(ctx, "77"); return err }},
		{"purchase", func(c *CompanyClient) error { _, err := c.Purchases().Get(ctx, "77"); return err }},
		{"purchaseorder", func(c *CompanyClient) error { _, err := c.PurchaseOrders().Get(ctx, "77"); return err }},
		{"reimbursecharge", func(c *CompanyClient) error { _, err := c.ReimburseCharges().Get(ctx, "77"); return err }},
		{"taxagency", func(c *CompanyClient) error { _, err := c.TaxAgencies().Get(ctx, "77"); return err }},
		{"taxcode", func(c *CompanyClient) error { _, err := c.TaxCodes().Get(ctx, "77"); return err }},
		{"taxrate", func(c *CompanyClient) error { _, err := c.TaxRates().Get(ctx, "77"); return err }},
		{"term", func(c *CompanyClient) error { _, err := c.Terms().Get(ctx, "77"); return err }},
		{"timeactivity", func(c *CompanyClient) error { _, err := c.TimeActivities().Get(ctx, "77"); return err }},
		{"transfer", func(c *CompanyClient) error { _, err := c.Transfers().Get(ctx, "77"); return err }},
		{"vendor", func(c *CompanyClient) error { _, err := c.Vendors().Get(ctx, "77"); return err }},
		{"vendorcredit", func(c *CompanyClient) error { _, err := c.VendorCredits().Get(ctx, "77"); return err }},
	}
	for _, tt := range gets {
		t.Run(tt.path, func(t *testing.T) {
			company, paths := faultServer(t, CodeInvalidProperty)

			err := tt.get(company)

			assert.ErrorIs(t, err, ErrNotFound)
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr, "the APIError is still reachable")
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			assert.Equal(t, []string{"GET /v3/company/123/" + tt.path + "/77"}, *paths)
		})
	}
}

func TestGetByIDOtherFaults(t *testing.T) {
	ctx := context.Background()

	// The documented not-found fault is recognised as before.
	company, _ := faultServer(t, CodeObjectNotFound)
	_, err := company.Customers().Get(ctx, "77")
	assert.ErrorIs(t, err, ErrNotFound)

	// Any other fault is not turned into "not found".
	company, _ = faultServer(t, "6000")
	_, err = company.Customers().Get(ctx, "77")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound)
	var apiErr *APIError
	assert.ErrorAs(t, err, &apiErr)
}

// On a write, an invalid property can be any property: it is not a missing
// object.
func TestInvalidPropertyOnAWriteIsNotNotFound(t *testing.T) {
	ctx := context.Background()
	company, _ := faultServer(t, CodeInvalidProperty)

	_, err := company.Customers().UpdateSparse(ctx, Customer{})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound)

	_, err = company.Customers().Query(ctx, "SELECT * FROM Customer")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound)
}
