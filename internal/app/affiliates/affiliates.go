// Package affiliates is the operator CLI behind `pug affiliates`. Postgres only.
package affiliates

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	coreaffiliates "github.com/pug-sh/pug/internal/core/affiliates"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/gen/repo/dbread"
	"github.com/sethvargo/go-envconfig"
)

type CLI struct {
	pgW *pgxpool.Pool
}

func New(ctx context.Context) (*CLI, error) {
	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return nil, fmt.Errorf("postgres config: %w", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return nil, fmt.Errorf("postgres writer pool: %w", err)
	}
	return &CLI{pgW: pgW}, nil
}

func (c *CLI) Close() { c.pgW.Close() }

// Show prints an org's referral and payments, or with no org every payment
// waiting for an operator.
func (c *CLI) Show(ctx context.Context, out io.Writer, orgID string) error {
	r := dbread.New(c.pgW)
	if orgID == "" {
		rows, err := r.ListAffiliatePaymentsInState(ctx, coreaffiliates.StateUnknown)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			_, err := fmt.Fprintln(out, "no payment is waiting for an operator")
			return err
		}
		return printPayments(out, rows)
	}

	ref, err := r.GetAffiliateReferralByOrgID(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err := fmt.Fprintf(out, "%s has no affiliate referral\n", orgID)
		return err
	}
	if err != nil {
		return err
	}
	lead := "waiting for the next pass"
	switch {
	case ref.LeadReportedAt.Valid:
		lead = "reported " + stamp(ref.LeadReportedAt)
	case ref.LeadError.Valid:
		lead = "refused: " + ref.LeadError.String
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "org\t%s\n", ref.OrgID)
	fmt.Fprintf(tw, "referral\t%s\n", ref.ReferralID)
	fmt.Fprintf(tw, "stored\t%s at %s\n", stamp(ref.CreateTime), ref.Source)
	fmt.Fprintf(tw, "by\t%s\n", orNone(ref.CustomerEmail))
	fmt.Fprintf(tw, "lead\t%s\n", lead)
	if err := tw.Flush(); err != nil {
		return err
	}

	rows, err := r.ListAffiliatePaymentsByOrgID(ctx, orgID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(out, "\nno payments reported")
		return err
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return err
	}
	return printPayments(out, rows)
}

// Resolve settles an unknown payment: sent when it is in Endorsely, and otherwise
// released for the next pass to send.
func (c *CLI) Resolve(ctx context.Context, out io.Writer, providerPaymentID string, sent bool, actor string) error {
	// cobra's required check still lets --actor "" through.
	if strings.TrimSpace(actor) == "" {
		return errors.New("--actor must not be blank")
	}
	row, err := coreaffiliates.Resolve(ctx, c.pgW, providerPaymentID, sent, actor)
	if errors.Is(err, coreaffiliates.ErrPaymentNotUnknown) {
		return fmt.Errorf("%s is %s, not unknown; nothing to resolve", providerPaymentID, row.State)
	}
	if err != nil {
		return err
	}
	if sent {
		_, err = fmt.Fprintf(out, "%s: marked sent\n", providerPaymentID)
	} else {
		_, err = fmt.Fprintf(out, "%s: released; the next pass sends it\n", providerPaymentID)
	}
	return err
}

// Retry releases every refused lead and payment for the next pass to send again.
func (c *CLI) Retry(ctx context.Context, out io.Writer) error {
	leads, payments, err := coreaffiliates.RetryRefused(ctx, c.pgW)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "released for the next pass: %d leads, %d payments\n", leads, payments)
	return err
}

func printPayments(out io.Writer, rows []dbread.AffiliatePayment) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PAID\tORG\tPAYMENT\tAMOUNT\tSTATE\tCOMMISSION\tENDORSELY ID\tRESOLVED BY\tNOTE")
	for _, p := range rows {
		commission := "-"
		if p.CommissionCents.Valid {
			commission = cents(p.CommissionCents.Int64)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s %s\t%s\t%s\t%s\t%s\t%s\n", stamp(p.PaidAt), p.OrgID, p.ProviderPaymentID,
			cents(p.AmountCents), p.Currency, p.State, commission, orNone(p.EndorselyID), orNone(p.ResolvedBy), orNone(p.Error))
	}
	return tw.Flush()
}

func cents(n int64) string {
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}
	return fmt.Sprintf("%s%d.%02d", sign, n/100, n%100)
}

func stamp(t pgtype.Timestamptz) string {
	if !t.Valid {
		return "-"
	}
	return t.Time.UTC().Format(time.DateTime)
}

func orNone(t pgtype.Text) string {
	if !t.Valid || t.String == "" {
		return "-"
	}
	return t.String
}
