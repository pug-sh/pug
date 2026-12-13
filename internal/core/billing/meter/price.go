package meter

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/gen/repo/dbwrite"
	"github.com/pug-sh/pug/internal/slogx"
)

// RecordPrices stores the catalog's prices, which the caller read, and each live
// deal's. It never fails the pass: a deal's product that could not be read keeps its
// last price, and one found misconfigured, which reconcile reports, loses it.
func (s *Service) RecordPrices(ctx context.Context, catalog []billing.ProductPrice) {
	prices := slices.Clone(catalog)
	deals, err := s.ledger.ListLiveCustomDealProducts(ctx, s.provider)
	if err != nil {
		slog.ErrorContext(ctx, "failed to list the live deals to price", slogx.Error(err))
		telemetry.RecordError(ctx, err)
	}
	for _, deal := range deals {
		plan, ok := entitlement.PlanBySlug(deal.BasePlanSlug)
		if !ok {
			continue
		}
		read, err := s.meter.VerifyMetering(ctx, plan.Tiers(), []string{deal.ProviderProductID})
		switch {
		case errors.Is(err, billing.ErrMeteringMisconfigured):
			read = []billing.ProductPrice{{ProductID: deal.ProviderProductID, Unpriced: err.Error()}}
		case err != nil:
			slog.WarnContext(ctx, "could not read a live deal's price; it keeps its last", slogx.Error(err),
				slog.String("org_id", deal.OrgID), slog.String("provider_product_id", deal.ProviderProductID))
			continue
		}
		prices = append(prices, read...)
	}
	for _, p := range prices {
		s.recordPrice(ctx, p)
	}
}

func (s *Service) recordPrice(ctx context.Context, p billing.ProductPrice) {
	var err error
	switch {
	case p.Unparseable:
		issue := fmt.Errorf("meter: cannot price product %s: %s", p.ProductID, p.Unpriced)
		slog.ErrorContext(ctx, "not pricing a product whose rate cannot be parsed", slogx.Error(issue),
			slog.String("provider_product_id", p.ProductID))
		telemetry.RecordError(ctx, issue)
		err = s.w.DeleteBillingProductPrice(ctx, p.ProductID)
	case p.Unpriced != "":
		slog.InfoContext(ctx, "not pricing a product whose list price is not its charge",
			slog.String("provider_product_id", p.ProductID), slog.String("reason", p.Unpriced))
		err = s.w.DeleteBillingProductPrice(ctx, p.ProductID)
	default:
		err = s.w.UpsertBillingProductPrice(ctx, dbwrite.UpsertBillingProductPriceParams{
			FixedFeeCents: p.FixedFeeCents, ProviderProductID: p.ProductID, TierRates: p.TierRates,
		})
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to record a product's price", slogx.Error(err),
			slog.String("provider_product_id", p.ProductID))
		telemetry.RecordError(ctx, err)
	}
}

// Bill is a period's stated tiers at its product's price, in cents before tax.
type Bill struct {
	FixedFeeCents int64
	TierCents     []int64
	TotalCents    int64
}

// Bill prices stated at productID's price as the meter pass last read it; false when
// there is none, or it is for another number of tiers.
func (r *Reader) Bill(ctx context.Context, productID string, stated Stated) (Bill, bool, error) {
	row, err := r.q.GetBillingProductPrice(ctx, productID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Bill{}, false, nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "failed to read a product's price", slogx.Error(err),
			slog.String("provider_product_id", productID))
		telemetry.RecordError(ctx, err)
		return Bill{}, false, err
	}
	b, ok := priceTiers(row.FixedFeeCents, row.TierRates, stated.Tiers)
	return b, ok, nil
}

// priceTiers rounds each tier to the cent on its own, half up, as an invoice line is.
// The provider rounds by its own rule, so a tier can differ from its line by a cent.
func priceTiers(fee int64, rates []string, tiers []int64) (Bill, bool) {
	if len(rates) != len(tiers) {
		return Bill{}, false
	}
	b := Bill{FixedFeeCents: fee, TierCents: make([]int64, len(tiers)), TotalCents: fee}
	for k, n := range tiers {
		rate, ok := new(big.Rat).SetString(rates[k])
		if !ok || rate.Sign() < 0 || n < 0 {
			return Bill{}, false
		}
		cents, ok := roundHalfUp(rate.Mul(rate, new(big.Rat).SetInt64(n)))
		if !ok || cents > math.MaxInt64-b.TotalCents {
			return Bill{}, false
		}
		b.TierCents[k] = cents
		b.TotalCents += cents
	}
	return b, true
}

// roundHalfUp is floor(x + 1/2) for a non-negative x, false past int64.
func roundHalfUp(x *big.Rat) (int64, bool) {
	num := new(big.Int).Lsh(x.Num(), 1)
	num.Add(num, x.Denom())
	q := num.Quo(num, new(big.Int).Lsh(x.Denom(), 1))
	return q.Int64(), q.IsInt64()
}
