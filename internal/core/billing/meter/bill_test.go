package meter_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/core/billing/meter"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
)

func TestRecordPricesStoresTheCatalogsAndEachLiveDeals(t *testing.T) {
	f := setup(t)
	if _, err := f.pg.PgW.Exec(t.Context(),
		`insert into billing_entitlements (org_id, plan_slug, provider_product_id, base_plan_slug)
		 values ($1, 'custom', 'prod_deal', $2)`, f.org, entitlement.SlugUsage); err != nil {
		t.Fatalf("seed deal: %v", err)
	}
	f.subscribe(t, entitlement.SlugCustom, "cus_1", d(10, 3), d(11, 3))
	tiers := entitlement.CurrentPlan().Tiers()
	f.meter.prices = map[string]corebilling.ProductPrice{
		"prod_deal": {FixedFeeCents: 5000, TierRates: slices.Repeat([]string{"0.0005"}, tiers)},
	}
	catalog := []corebilling.ProductPrice{{ProductID: "prod_u", FixedFeeCents: 900, TierRates: slices.Repeat([]string{"0.0011"}, tiers)}}
	f.svc.RecordPrices(t.Context(), catalog)

	reader := meter.NewReader(dbread.New(f.pg.PgW))
	stated := meter.Stated{Tiers: make([]int64, tiers)}
	stated.Tiers[0] = 1_000_000
	bill := func(product string) (meter.Bill, bool) {
		t.Helper()
		b, ok, err := reader.Bill(t.Context(), product, stated)
		if err != nil {
			t.Fatalf("Bill(%s): %v", product, err)
		}
		return b, ok
	}
	if b, ok := bill("prod_u"); !ok || b.TotalCents != 900+1100 {
		t.Errorf("the catalog's bill = %+v, %v; want a 900 cent fee and 1,100 cents of tier 1", b, ok)
	}
	if b, ok := bill("prod_deal"); !ok || b.TotalCents != 5000+500 {
		t.Errorf("the deal's bill = %+v, %v; want its own 5,000 cent fee and 500 cents of tier 1", b, ok)
	}

	// Each pass overwrites what the last stored.
	f.svc.RecordPrices(t.Context(), []corebilling.ProductPrice{{ProductID: "prod_u", FixedFeeCents: 1000, TierRates: slices.Repeat([]string{"0.002"}, tiers)}})
	if b, ok := bill("prod_u"); !ok || b.TotalCents != 1000+2000 {
		t.Errorf("the repriced catalog's bill = %+v, %v; want a 1,000 cent fee and 2,000 cents of tier 1", b, ok)
	}

	// A read that failed says nothing about the price, so the last one stays.
	f.meter.unreadable = errors.New("dodo: get product: 503 Service Unavailable")
	f.svc.RecordPrices(t.Context(), nil)
	if b, ok := bill("prod_deal"); !ok || b.TotalCents != 5000+500 {
		t.Errorf("a deal whose product could not be read has bill %+v, %v; want its last, 5,500 cents", b, ok)
	}

	// A product found misconfigured would bill other than its list price.
	f.meter.unreadable = fmt.Errorf("dodo: %w: tier 2 has no meter", corebilling.ErrMeteringMisconfigured)
	f.svc.RecordPrices(t.Context(), nil)
	if b, ok := bill("prod_deal"); ok {
		t.Errorf("a misconfigured deal's bill = %+v, want none", b)
	}

	// A rate pug cannot parse loses the price too.
	f.svc.RecordPrices(t.Context(), []corebilling.ProductPrice{{ProductID: "prod_u", Unpriced: `tier 1's rate "1e-3" is not a decimal`, Unparseable: true}})
	if b, ok := bill("prod_u"); ok {
		t.Errorf("an unparseable product's bill = %+v, want none", b)
	}

	// A list price that is not the charge must not be shown as one.
	f.svc.RecordPrices(t.Context(), catalog)
	f.svc.RecordPrices(t.Context(), []corebilling.ProductPrice{{ProductID: "prod_u", Unpriced: "its price carries a discount"}})
	if b, ok := bill("prod_u"); ok {
		t.Errorf("an unpriced product's bill = %+v, want none", b)
	}
}
