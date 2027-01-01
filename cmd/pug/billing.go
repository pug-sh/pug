package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	appbilling "github.com/pug-sh/pug/internal/app/billing"
	"github.com/pug-sh/pug/internal/core/billing/entitlement"
	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/spf13/cobra"
)

// The tree is built by a function so a test can take a fresh one: cobra keeps
// parsed flag state on the command it is bound to.
var billingCmd = newBillingCmd()

func newBillingCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "billing",
		Short: "Set and inspect org billing entitlements",
		Long: "Operator commands for the entitlement store: an org's free allowance, its\n" +
			"retention and any negotiated deal. Postgres only: no payments provider is\n" +
			"contacted, and no price is ever written here. Every write is attributed to\n" +
			"--actor and appended to the org's history in the same transaction.",
	}

	for _, c := range []*cobra.Command{
		newBillingShowCmd(),
		newBillingSetCmd(),
		newBillingClearCmd(),
	} {
		// Cobra reads this off the executed command, not its parent: without it a
		// failed query prints the usage block under the error.
		c.SilenceUsage = true
		cmd.AddCommand(c)
	}
	return cmd
}

func newBillingShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "show <org-id>",
		Short: "Print the resolved entitlement and the stored row beneath it",
		Args:  cobra.ExactArgs(1),
		RunE: billingRunE(func(ctx context.Context, cli *appbilling.CLI, cmd *cobra.Command, orgID string) error {
			history, _ := cmd.Flags().GetBool("history")
			return cli.Show(ctx, cmd.OutOrStdout(), orgID, history)
		}),
	}
	cmd.Flags().Bool("history", false, "also print the org's recorded changes, newest first")
	return cmd
}

func newBillingSetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "set <org-id>",
		Short: "Put an org on free or a deal, merging the flags given over whatever is stored",
		Long: "Sets free (with any comped overrides) or custom (a deal: its provider product\n" +
			"and negotiated terms). A deal splits over the plan current when its product is\n" +
			"set, pinned on its row; a renewal on the same product keeps the pin. A usage\n" +
			"plan is held only through a subscription, so it is never set here. Omitting an\n" +
			"override flag leaves the stored value alone (the common re-set is a renewal\n" +
			"on terms that have not changed), and passing its empty value (--events 0,\n" +
			"--retention-days 0, --domain-names=false, --name \"\", --anchor-day 0,\n" +
			"--until \"\") clears it back to the default. A deal refuses --events 0: pass\n" +
			"--events 1 to bill from the first event.\n\n" +
			"--retention-days applies on its own: billing on or off, with or without a deal,\n" +
			"and past --until. Only --retention-days 0 or `clear` removes it.\n\n" +
			"--recordings and --recordings-days are terms like --events: on custom they apply\n" +
			"while the deal's subscription is live, on free through --until. Setting free\n" +
			"with no --until drops the ones not given again. An org without them gets what\n" +
			"every org does. With billing off only --recordings-days means anything.\n\n" +
			"--domain-names is a term for free alone: it lets an org without a subscription\n" +
			"add names on its own domains. A live one, a deal's too, brings them by itself.\n\n" +
			"--until is INCLUSIVE of the date given: --until 2026-12-31 runs the terms\n" +
			"through all of 31 December, and `show` prints the stored instant, which is\n" +
			"therefore the 1st.",
		Args: cobra.ExactArgs(1),
		RunE: billingRunE(func(ctx context.Context, cli *appbilling.CLI, cmd *cobra.Command, orgID string) error {
			change, err := billingChange(cmd)
			if err != nil {
				return err
			}
			actor, _ := cmd.Flags().GetString("actor")
			err = cli.Set(ctx, cmd.OutOrStdout(), orgID, actor, change)
			// The service owns which slugs exist; naming them is a help message.
			if errors.Is(err, entitlement.ErrPlanNotFound) {
				return fmt.Errorf("%w %q (want %s)", err, change.PlanSlug, strings.Join(entitlement.AssignableSlugs(), ", "))
			}
			return err
		}),
	}
	cmd.Flags().String("plan", "", "free, or custom for a negotiated deal")
	cmd.Flags().Int64("events", 0, "negotiated monthly free allowance; 0 clears the override, except on a deal")
	cmd.Flags().Int64("retention-days", 0, "days of event history this org keeps, billing on or off; 0 clears the override")
	cmd.Flags().Int64("recordings", 0, "session replay recordings this org may make per usage period; 0 clears it, back to what every org gets")
	cmd.Flags().Int64("recordings-days", 0, fmt.Sprintf("days this org's recordings are kept, %d or more; 0 clears it, back to %d", entitlement.DefaultRecordingsDays, entitlement.DefaultRecordingsDays))
	cmd.Flags().Bool("domain-names", false, "let this org add names on its own domains without a subscription; =false clears it")
	cmd.Flags().String("name", "", "display name shown to the org; empty clears the override")
	cmd.Flags().Int("anchor-day", 0, "day of month the usage period turns over (1-31); 0 clears the override")
	cmd.Flags().String("until", "", "last day the deal runs, YYYY-MM-DD and inclusive; empty clears it")
	cmd.Flags().String("note", "", "free text an operator settles a renewal argument from; empty clears it")
	cmd.Flags().String("provider-product", "", "provider product a negotiated deal is bought against; empty clears it")
	mustMarkRequired(cmd, "plan")
	requireActor(cmd)
	return cmd
}

func newBillingClearCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "clear <org-id>",
		Short: "Delete the stored row, returning the org to the free allowance",
		Args:  cobra.ExactArgs(1),
		RunE: billingRunE(func(ctx context.Context, cli *appbilling.CLI, cmd *cobra.Command, orgID string) error {
			actor, _ := cmd.Flags().GetString("actor")
			return cli.Clear(ctx, cmd.OutOrStdout(), orgID, actor)
		}),
	}
	requireActor(cmd)
	return cmd
}

// A flag left off is nil, which keeps the stored value; a flag given its empty
// value is a clear.
func billingChange(cmd *cobra.Command) (entitlement.Change, error) {
	flags := cmd.Flags()
	planSlug, _ := flags.GetString("plan")
	change := entitlement.Change{
		PlanSlug:          planSlug,
		IncludedEvents:    flagIfSet(cmd, "events", flags.GetInt64),
		RetentionDays:     flagIfSet(cmd, "retention-days", flags.GetInt64),
		RecordingsLimit:   flagIfSet(cmd, "recordings", flags.GetInt64),
		RecordingsDays:    flagIfSet(cmd, "recordings-days", flags.GetInt64),
		DomainNames:       flagIfSet(cmd, "domain-names", flags.GetBool),
		DisplayName:       flagIfSet(cmd, "name", flags.GetString),
		AnchorDay:         flagIfSet(cmd, "anchor-day", flags.GetInt),
		Note:              flagIfSet(cmd, "note", flags.GetString),
		ProviderProductID: flagIfSet(cmd, "provider-product", flags.GetString),
	}
	if err := checkOverrides(change); err != nil {
		return entitlement.Change{}, err
	}
	endsAt, err := contractEnd(cmd)
	if err != nil {
		return entitlement.Change{}, err
	}
	change.ContractEndsAt = endsAt
	return change, nil
}

func checkOverrides(change entitlement.Change) error {
	switch {
	case change.IncludedEvents != nil && *change.IncludedEvents < 0:
		return errors.New("--events cannot be negative; pass 0 to clear the override")
	case change.RetentionDays != nil && *change.RetentionDays < 0:
		return errors.New("--retention-days cannot be negative; pass 0 to clear the override")
	case change.RecordingsLimit != nil && *change.RecordingsLimit < 0:
		return errors.New("--recordings cannot be negative; pass 0 to clear it")
	case change.RecordingsDays != nil && *change.RecordingsDays != 0 && *change.RecordingsDays < entitlement.DefaultRecordingsDays:
		return fmt.Errorf("--recordings-days must be %d or more; pass 0 to clear it", entitlement.DefaultRecordingsDays)
	case change.AnchorDay != nil && (*change.AnchorDay < 0 || *change.AnchorDay > 31):
		return errors.New("--anchor-day must be between 1 and 31, or 0 to clear it")
	}
	return nil
}

// --until names the last day the deal runs; the resolver compares half-open, so
// the stored instant is the following midnight.
func contractEnd(cmd *cobra.Command) (*time.Time, error) {
	raw := flagIfSet(cmd, "until", cmd.Flags().GetString)
	if raw == nil {
		return nil, nil
	}
	var endsAt time.Time
	if *raw != "" {
		day, err := time.Parse(time.DateOnly, *raw)
		if err != nil {
			return nil, fmt.Errorf("--until must be a YYYY-MM-DD date, got %q", *raw)
		}
		endsAt = entitlement.ContractEndExclusive(day)
	}
	return &endsAt, nil
}

// The dropped error is an unregistered name: a wiring typo, not operator input.
func flagIfSet[T any](cmd *cobra.Command, name string, get func(string) (T, error)) *T {
	if !cmd.Flags().Changed(name) {
		return nil
	}
	v, _ := get(name)
	return &v
}

// Logs move to stderr so a command's report is the only thing on stdout. args[0]
// is the org id: every billing command declares ExactArgs(1).
func billingRunE(fn func(context.Context, *appbilling.CLI, *cobra.Command, string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer done()

		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
		dotenv.LoadOrExit(ctx)

		cli, err := appbilling.New(ctx)
		if err != nil {
			return err
		}
		defer cli.Close()

		return fn(ctx, cli, cmd, args[0])
	}
}

func requireActor(cmd *cobra.Command) {
	cmd.Flags().String("actor", "", "who is making this change, recorded in the history (e.g. \"ops/INV-123\")")
	mustMarkRequired(cmd, "actor")
}

// A flag name that does not exist is a wiring typo, not operator input.
func mustMarkRequired(cmd *cobra.Command, names ...string) {
	for _, name := range names {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(fmt.Sprintf("pug: %s has no %s flag: %v", cmd.Name(), name, err))
		}
	}
}
