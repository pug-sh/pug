package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	appaffiliates "github.com/pug-sh/pug/internal/app/affiliates"
	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/spf13/cobra"
)

var affiliatesCmd = newAffiliatesCmd()

func newAffiliatesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "affiliates",
		Short: "Inspect and resolve affiliate reports as an operator",
	}
	show := &cobra.Command{
		Use:          "show [<org-id>]",
		Short:        "Print an org's referral and payments, or every payment waiting for an operator",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			orgID := ""
			if len(args) == 1 {
				orgID = args[0]
			}
			return withAffiliatesCLI(cmd, func(ctx context.Context, cli *appaffiliates.CLI) error {
				return cli.Show(ctx, cmd.OutOrStdout(), orgID)
			})
		},
	}
	resolve := &cobra.Command{
		Use:   "resolve <provider-payment-id> --sent|--resend --actor <who>",
		Short: "Settle a payment whose report may or may not have reached Endorsely",
		Long: "The job never sends an unknown payment again, and sends no payment while one\n" +
			"is unknown. Look for the conversion in Endorsely first: --sent when it is\n" +
			"there, --resend when it is not, so the next pass sends it. The payment's row\n" +
			"keeps --actor.",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			sent, err := resolveSent(cmd)
			if err != nil {
				return err
			}
			actor, _ := cmd.Flags().GetString("actor")
			return withAffiliatesCLI(cmd, func(ctx context.Context, cli *appaffiliates.CLI) error {
				return cli.Resolve(ctx, cmd.OutOrStdout(), args[0], sent, actor)
			})
		},
	}
	resolve.Flags().Bool("sent", false, "the conversion is in Endorsely")
	resolve.Flags().Bool("resend", false, "the conversion is not in Endorsely; send it again")
	resolve.Flags().String("actor", "", "who settled it, recorded on the payment's row (e.g. \"praveen/endorsely-checked\")")
	resolve.MarkFlagsMutuallyExclusive("sent", "resend")
	resolve.MarkFlagsOneRequired("sent", "resend")
	mustMarkRequired(resolve, "actor")
	retry := &cobra.Command{
		Use:   "retry",
		Short: "Send every refused lead and payment again on the next pass",
		Long: "A refusal recorded nothing in Endorsely, so sending again is safe. Run it once\n" +
			"the cause is fixed, such as a wrong PUG_ENDORSELY_ORG_ID.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withAffiliatesCLI(cmd, func(ctx context.Context, cli *appaffiliates.CLI) error {
				return cli.Retry(ctx, cmd.OutOrStdout())
			})
		},
	}
	cmd.AddCommand(show, resolve, retry)
	return cmd
}

// resolveSent reads the one flag set true: --resend=false must not resend.
func resolveSent(cmd *cobra.Command) (bool, error) {
	sent, _ := cmd.Flags().GetBool("sent")
	resend, _ := cmd.Flags().GetBool("resend")
	if sent == resend {
		return false, errors.New("pass exactly one of --sent and --resend")
	}
	return sent, nil
}

func withAffiliatesCLI(cmd *cobra.Command, fn func(context.Context, *appaffiliates.CLI) error) error {
	ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer done()

	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	dotenv.LoadOrExit(ctx)

	cli, err := appaffiliates.New(ctx)
	if err != nil {
		return err
	}
	defer cli.Close()
	return fn(ctx, cli)
}
