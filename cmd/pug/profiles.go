package main

import (
	"context"

	appprofiles "github.com/pug-sh/pug/internal/app/profiles"
	"github.com/spf13/cobra"
)

const aMessageNumber = "a message number, such as `pug profiles failed` prints"

var profilesToolCmd = newProfilesCmd()

func newProfilesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profiles",
		Short: "Find and restore changes to people that were never stored, as an operator",
	}
	failed := &cobra.Command{
		Use:   "failed [<message>]",
		Short: "List the messages that the profile workers gave up on, or describe one message",
		Long: "The profile workers give up on a message after five tries, or at once if it can never\n" +
			"be stored. NATS then keeps it in the DLQ for 30 days. This lists those messages and\n" +
			"why each failed. An identify is what an app said about a person. Out of it come an\n" +
			"upsert, the person for ClickHouse, and an alias, whose an anonymous id is. With a\n" +
			"message's number, it prints when that message was accepted, why it failed, and the\n" +
			"names of the traits in it.\n\n" +
			"It reads only NATS, so it works while a database is down.",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			numbers, err := messageNumbers(args, aMessageNumber)
			if err != nil {
				return err
			}
			return withDLQ(cmd, appprofiles.New, func(ctx context.Context, cli *appprofiles.CLI) error {
				if len(numbers) == 1 {
					return cli.FailedMessage(ctx, cmd.OutOrStdout(), numbers[0])
				}
				return cli.Failed(ctx, cmd.OutOrStdout())
			})
		},
	}
	restore := &cobra.Command{
		Use:   "restore [<message>...] [--dry-run]",
		Short: "Send what is still true of the failed messages to the profile workers",
		Long: "Looks each message in the DLQ up in Postgres and ClickHouse, sends the workers what is\n" +
			"missing, waits for them, and removes a message from the DLQ once nothing of it is\n" +
			"missing. With numbers it looks at those messages instead, in the DLQ or not.\n\n" +
			"An old change can't undo a newer one. To know what came later, this reads all that\n" +
			"NATS accepted since the oldest of the messages, or everything if one of them is an\n" +
			"alias. It leaves out each trait that was set again since, and an anonymous id or a\n" +
			"device that was used again. Deleted projects and erased people are left out.\n\n" +
			"Fix the cause first: when none of the first 10 messages can be stored, it sends no\n" +
			"more. It can be stopped at any moment and run again. A pass of `pug cron erasure`\n" +
			"that starts meanwhile does nothing. It needs the server's DATABASE_URL and the\n" +
			"workers' NATS_URL and CLICKHOUSE_URL.",
		Example: "  pug profiles restore --dry-run\n" +
			"  pug profiles restore\n" +
			"  pug profiles restore 48211 48212",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			numbers, err := messageNumbers(args, aMessageNumber)
			if err != nil {
				return err
			}
			dryRun, _ := cmd.Flags().GetBool("dry-run")
			return withDLQ(cmd, appprofiles.New, func(ctx context.Context, cli *appprofiles.CLI) error {
				return cli.Restore(ctx, cmd.OutOrStdout(), appprofiles.RestoreOptions{Messages: numbers, DryRun: dryRun})
			})
		},
	}
	restore.Flags().Bool("dry-run", false, "print what a restore would do, and change nothing")
	cmd.AddCommand(failed, restore)
	return cmd
}
