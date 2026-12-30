package dodo

import (
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"
)

func TestSucceededPaymentIDsReadsEveryPageFromZero(t *testing.T) {
	var queries []url.Values
	srv := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		queries = append(queries, q)
		body := `{"items":[]}`
		if q.Get("page_number") == "0" {
			body = `{"items":[{"payment_id":"pay_1"},{"payment_id":"pay_2"}]}`
		}
		jsonHandler(t, http.StatusOK, body, nil).ServeHTTP(w, r)
	})
	since := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	ids, err := apiClient(t, srv).SucceededPaymentIDs(t.Context(), "sub_1", since)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []string{"pay_1", "pay_2"}) {
		t.Errorf("ids = %v", ids)
	}
	if len(queries) != 2 || queries[0].Get("page_number") != "0" || queries[1].Get("page_number") != "1" {
		t.Fatalf("queries = %v, want pages 0 then 1", queries)
	}
	q := queries[0]
	if q.Get("subscription_id") != "sub_1" || q.Get("status") != "succeeded" {
		t.Errorf("filters = %v", q)
	}
	if got, err := time.Parse(time.RFC3339, q.Get("created_at_gte")); err != nil || !got.Equal(since) {
		t.Errorf("created_at_gte = %q", q.Get("created_at_gte"))
	}
}

func TestFetchPaymentReadsTotalAndTax(t *testing.T) {
	body := `{"payment_id":"pay_1","created_at":"2026-12-01T10:30:00Z","currency":"USD","total_amount":4720,"tax":720,"status":"succeeded"}`
	mux := http.NewServeMux()
	mux.Handle("/payments/pay_1", jsonHandler(t, http.StatusOK, body, nil))

	p, err := apiClient(t, mux).FetchPayment(t.Context(), "pay_1")
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "pay_1" || p.Currency != "USD" || p.Total != 4720 || p.Tax != 720 ||
		!p.PaidAt.Equal(time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)) {
		t.Errorf("payment = %+v", p)
	}
}

func TestFetchPaymentWithNullTaxFailsOnlyOnACharge(t *testing.T) {
	cases := []struct {
		name    string
		total   string
		wantErr bool
	}{
		{"card update", "0", false},
		{"charge", "4720", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"payment_id":"pay_1","created_at":"2026-12-01T10:30:00Z","currency":"USD","total_amount":` + tc.total + `,"tax":null,"status":"succeeded"}`
			mux := http.NewServeMux()
			mux.Handle("/payments/pay_1", jsonHandler(t, http.StatusOK, body, nil))

			p, err := apiClient(t, mux).FetchPayment(t.Context(), "pay_1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("payment = %+v, err = %v, want error %t", p, err, tc.wantErr)
			}
		})
	}
}

func TestDecodePayment(t *testing.T) {
	p, err := DecodePayment([]byte(`{"type":"payment.failed","timestamp":"2026-12-01T10:31:00Z","data":{
		"payment_id":"pay_1","subscription_id":"sub_1","created_at":"2026-12-01T10:30:00Z","currency":"USD","total_amount":4720,"tax":720,
		"error_code":"card_declined","error_message":"Ask the customer for another card."}}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.PaymentID != "pay_1" || p.SubscriptionID != "sub_1" || !p.CreatedAt.Equal(time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC)) ||
		p.Currency != "USD" || p.TotalAmount != 4720 || p.Tax == nil || *p.Tax != 720 || p.ErrorCode == nil || *p.ErrorCode != "card_declined" {
		t.Errorf("payment = %+v", p)
	}
	p, err = DecodePayment([]byte(`{"type":"payment.succeeded","data":{"payment_id":"pay_2","created_at":"2026-12-01T10:30:00Z","total_amount":4720,"tax":null,"error_code":null}}`))
	if err != nil || p.PaymentID != "pay_2" || p.Tax != nil || p.ErrorCode != nil {
		t.Errorf("payment = %+v, %v; want it without a tax, which nobody knows, and without a reason", p, err)
	}
	for name, delivery := range map[string]string{
		"no JSON":                  `{`,
		"another shape":            `{"type":"payment.failed","data":{"payment_id":"pay_1","created_at":"2026-12-01T10:30:00Z","total_amount":"47.20"}}`,
		"a payment without an id":  `{"type":"payment.failed","data":{"id":"pay_1","created_at":"2026-12-01T10:30:00Z"}}`,
		"a payment without a time": `{"type":"payment.failed","data":{"payment_id":"pay_1"}}`,
	} {
		if p, err := DecodePayment([]byte(delivery)); err == nil {
			t.Errorf("%s was read as %+v", name, p)
		}
	}
}
