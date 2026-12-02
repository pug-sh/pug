// Package affiliates runs one affiliate reporting pass: each new referral's lead,
// then each payment, to Endorsely.
package affiliates

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pug-sh/pug/internal/app/cron"
	"github.com/pug-sh/pug/internal/app/payments"
	coreaffiliates "github.com/pug-sh/pug/internal/core/affiliates"
	corebilling "github.com/pug-sh/pug/internal/core/billing"
	"github.com/pug-sh/pug/internal/deps/endorsely"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/telemetry"
	"github.com/pug-sh/pug/internal/slogx"
	"github.com/sethvargo/go-envconfig"
	"go.opentelemetry.io/otel"
)

// A hung pass holds the lock, and every later run exits 0 on it.
const passTimeout = 10 * time.Minute

type config struct {
	Provider string `env:"PUG_BILLING_PROVIDER"`
}

// Run reports once and returns. The program off and lock contention exit 0.
func Run(ctx context.Context) error {
	closeOtel, err := telemetry.SetupSDK(ctx)
	if err != nil {
		return err
	}
	defer telemetry.ShutdownOnExit(ctx, closeOtel)

	ctx, span := otel.Tracer("cron/affiliates").Start(ctx, "affiliates.pass")
	defer span.End()

	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()

	var endorselyCfg endorsely.Config
	if err := envconfig.Process(ctx, &endorselyCfg); err != nil {
		return setupFailed(ctx, "endorsely config", err)
	}
	client, err := endorsely.New(endorselyCfg)
	if err != nil {
		return setupFailed(ctx, "endorsely config", err)
	}
	if client == nil {
		slog.InfoContext(ctx, "the affiliate program is off (PUG_ENDORSELY_API_SECRET unset); nothing to do")
		return nil
	}

	var billingCfg corebilling.Config
	if err := envconfig.Process(ctx, &billingCfg); err != nil {
		return setupFailed(ctx, "billing config", err)
	}
	var reader coreaffiliates.PaymentReader
	provider := ""
	if billingCfg.Enabled {
		var cfg config
		if err := envconfig.Process(ctx, &cfg); err != nil {
			return setupFailed(ctx, "payments config", err)
		}
		pay, err := payments.New(ctx, cfg.Provider)
		if err != nil {
			return setupFailed(ctx, "payments provider", err)
		}
		if pay != nil {
			provider = pay.Provider.Name()
			if pay.Charges != nil {
				reader = charges{pay.Charges}
			}
		}
	}

	var pgCfg postgres.Config
	if err := envconfig.Process(ctx, &pgCfg); err != nil {
		return setupFailed(ctx, "postgres config", err)
	}
	pgW, err := postgres.NewWriterPool(ctx, &pgCfg)
	if err != nil {
		return setupFailed(ctx, "postgres writer pool", err)
	}
	defer pgW.Close()

	err = cron.WithLock(ctx, pgW, cron.JobAffiliates, func(ctx context.Context) error {
		rep, err := coreaffiliates.NewPass(pgW, client, reader, provider).Run(ctx)
		slog.InfoContext(ctx, "affiliate pass",
			slog.Int("leads_sent", rep.LeadsSent), slog.Int("leads_refused", rep.LeadsRefused), slog.Int("leads_unknown", rep.LeadsUnknown),
			slog.Int("payments_sent", rep.PaymentsSent), slog.Int("payments_refused", rep.PaymentsRefused),
			slog.Int("payments_skipped", rep.PaymentsSkipped), slog.Int64("payments_unknown", rep.Unknown))
		return err
	})
	if errors.Is(err, cron.ErrLockHeld) {
		slog.InfoContext(ctx, "another pass holds the affiliates lock; nothing to do")
		return nil
	}
	if err != nil {
		slog.ErrorContext(ctx, "affiliate pass failed", slogx.Error(err))
		telemetry.RecordErrorOnSpan(span, err)
		return err
	}
	return nil
}

// charges hands the provider's payment reads to the pass, which declares its own
// Payment because core/affiliates must not import core/billing (billing.md, invariant 1).
type charges struct{ corebilling.PaymentReader }

func (c charges) FetchPayment(ctx context.Context, paymentID string) (coreaffiliates.Payment, error) {
	p, err := c.PaymentReader.FetchPayment(ctx, paymentID)
	return coreaffiliates.Payment(p), err
}

func setupFailed(ctx context.Context, step string, err error) error {
	err = fmt.Errorf("affiliate pass setup: %s: %w", step, err)
	slog.ErrorContext(ctx, "affiliate pass setup failed", slogx.Error(err), slog.String("step", step))
	telemetry.RecordError(ctx, err)
	return err
}
