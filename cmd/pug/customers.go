package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	appcustomers "github.com/pug-sh/pug/internal/app/customers"
	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/spf13/cobra"
)

var customersCmd = newCustomersCmd()

func newCustomersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "customers",
		Short: "Leave an account out of the events about pug's own customers",
		Long: "Operator commands for whoever objects to events about their use of pug\n" +
			"(docs/architecture/self-analytics.md). They use only Postgres.",
	}
	optOut := &cobra.Command{
		Use:   "opt-out <email>",
		Short: "End the events about an account's use of pug",
		Long: "Ends the events about an account's use of pug: those the server sends, and the\n" +
			"dashboard's own. If it is the first admin of an organization, nothing is told\n" +
			"of the organization either. Events that were sent before stay, and it prints\n" +
			"the call that erases them. Running it again changes nothing.",
		RunE: customersRunE(func(ctx context.Context, cli *appcustomers.CLI, cmd *cobra.Command, email string) error {
			actor, _ := cmd.Flags().GetString("actor")
			return cli.OptOut(ctx, cmd.OutOrStdout(), email, actor)
		}),
	}
	optOut.Flags().String("actor", "", "who enters it, kept on the account (e.g. \"ops/TICKET-1\")")
	mustMarkRequired(optOut, "actor")
	optIn := &cobra.Command{
		Use:   "opt-in <email>",
		Short: "Take an opt-out back",
		Long: "Takes an opt-out back from now on. What happened before and wasn't sent yet\n" +
			"never is.",
		RunE: customersRunE(func(ctx context.Context, cli *appcustomers.CLI, cmd *cobra.Command, email string) error {
			return cli.OptIn(ctx, cmd.OutOrStdout(), email)
		}),
	}
	for _, c := range []*cobra.Command{optOut, optIn} {
		c.Args = cobra.ExactArgs(1)
		c.SilenceUsage = true
		cmd.AddCommand(c)
	}
	return cmd
}

// Logs move to stderr so a command's report is the only thing on stdout.
func customersRunE(fn func(ctx context.Context, cli *appcustomers.CLI, cmd *cobra.Command, email string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer done()

		slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
		dotenv.LoadOrExit(ctx)

		cli, err := appcustomers.New(ctx)
		if err != nil {
			return err
		}
		defer cli.Close()

		return fn(ctx, cli, cmd, args[0])
	}
}
