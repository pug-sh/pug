package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/pug-sh/pug/internal/core/appverification"
	"github.com/pug-sh/pug/internal/deps/postgres"
	"github.com/pug-sh/pug/internal/deps/storeverify"
	"github.com/pug-sh/pug/internal/dotenv"
	"github.com/sethvargo/go-envconfig"
	"github.com/spf13/cobra"
)

const maxAppCredentialSize = 64 << 10

func newAppsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "apps",
		Short: "Operate Google Play and App Store Connect verification claims",
	}
	var actor, inviteEmail, googleAccountID, appleKeyID, credentialFile string
	cmd.PersistentFlags().StringVar(&actor, "actor", "", "operator and optional ticket reference recorded in the claim audit")
	if err := cmd.MarkPersistentFlagRequired("actor"); err != nil {
		panic(err)
	}

	assign := appClaimCommand("assign", "Assign a fresh verifier to a pending claim",
		func(ctx context.Context, svc *appverification.Service, _ *cobra.Command, args []string) (appverification.Claim, error) {
			return svc.Assign(ctx, args[0], args[1], actor, inviteEmail, googleAccountID)
		})
	assign.Flags().StringVar(&inviteEmail, "verifier-email", "", "fresh Google service account or dedicated Apple Account primary email")
	assign.Flags().StringVar(&googleAccountID, "google-account-id", "", "unique ID of the assigned Google service account")
	mustMarkRequired(assign, "verifier-email")

	bind := appClaimCommand("bind-apple-key", "Bind an individual key from the assigned Apple Account after accepting the invitation",
		func(ctx context.Context, svc *appverification.Service, _ *cobra.Command, args []string) (appverification.Claim, error) {
			return svc.BindAppleKey(ctx, args[0], args[1], actor, appleKeyID)
		})
	bind.Flags().StringVar(&appleKeyID, "key-id", "", "individual key ID from the assigned Apple Account profile")
	mustMarkRequired(bind, "key-id")

	verify := appClaimCommand("verify", "Confirm the assigned verifier has access to the exact app",
		func(ctx context.Context, svc *appverification.Service, cmd *cobra.Command, args []string) (appverification.Claim, error) {
			return svc.Verify(ctx, args[0], args[1], actor, func(ctx context.Context, claim appverification.Claim) (string, error) {
				input, err := readAppCredential(ctx, cmd.InOrStdin(), credentialFile)
				if err != nil {
					return "", err
				}
				switch claim.Provider {
				case appverification.GooglePlay:
					client, err := storeverify.NewGoogle(input)
					if err != nil {
						return "", err
					}
					return client.Verify(ctx, claim.InviteEmail, claim.GoogleAccountID, claim.AppID)
				case appverification.AppStoreConnect:
					client, err := storeverify.NewApple(claim.AppleKeyID, input)
					if err != nil {
						return "", err
					}
					return client.Verify(ctx, claim.AppleKeyID, claim.AppID)
				default:
					return "", appverification.ErrInvalidInput
				}
			})
		})
	verify.Flags().StringVar(&credentialFile, "credential-file", "", "protected service-account JSON or individual Apple .p8, or - for stdin")
	mustMarkRequired(verify, "credential-file")

	revoke := appClaimCommand("revoke", "Revoke an app claim and release its verified binding",
		func(ctx context.Context, svc *appverification.Service, _ *cobra.Command, args []string) (appverification.Claim, error) {
			return svc.RevokeByOperator(ctx, args[0], args[1], actor)
		})

	cmd.AddCommand(assign, bind, verify, revoke)
	return cmd
}

func appClaimCommand(name, description string, action func(context.Context, *appverification.Service, *cobra.Command, []string) (appverification.Claim, error)) *cobra.Command {
	return &cobra.Command{
		Use:          name + " <project-id> <claim-id>",
		Short:        description,
		Args:         cobra.ExactArgs(2),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, done := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer done()
			dotenv.LoadOrExit(ctx)

			var cfg postgres.Config
			if err := envconfig.Process(ctx, &cfg); err != nil {
				return fmt.Errorf("postgres config: %w", err)
			}
			pool, err := postgres.NewWriterPool(ctx, &cfg)
			if err != nil {
				return err
			}
			defer pool.Close()

			claim, err := action(ctx, appverification.NewService(pool), cmd, args)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if _, err := fmt.Fprintf(out, "%s (%s %s) %s\n", claim.ID, claim.Provider, claim.AppID, claim.State); err != nil {
				return err
			}
			if claim.State == appverification.AwaitingStoreAccess {
				_, err = fmt.Fprintf(out, "Invite verifier %s\n", claim.InviteEmail)
			}
			return err
		},
	}
}

// readAppCredential reads the verifier credential from a file, or from stdin
// for "-". The command turns Ctrl-C into a canceled ctx, and this returns then
// even while stdin is open with nothing to read. Nothing here can end a read
// that stdin leaves waiting, so the worker stays in it until the process exits,
// which happens as soon as the command returns.
func readAppCredential(ctx context.Context, stdin io.Reader, filename string) ([]byte, error) {
	if filename == "" {
		return nil, errors.New("credential file is required")
	}
	type result struct {
		raw []byte
		err error
	}
	read := make(chan result, 1) // buffered: a read that ends after a cancel never blocks its worker
	go func() {
		raw, err := loadAppCredential(stdin, filename)
		read <- result{raw, err}
	}()
	select {
	case r := <-read:
		return r.raw, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("read verifier credential: %w", ctx.Err())
	}
}

func loadAppCredential(stdin io.Reader, filename string) ([]byte, error) {
	input := stdin
	if filename != "-" {
		file, err := os.Open(filename) //nolint:gosec // The local operator explicitly selects the credential path.
		if err != nil {
			return nil, fmt.Errorf("open verifier credential: %w", err)
		}
		defer file.Close()
		input = file
	}
	raw, err := io.ReadAll(io.LimitReader(input, maxAppCredentialSize+1))
	if err != nil {
		return nil, fmt.Errorf("read verifier credential: %w", err)
	}
	if len(raw) == 0 || len(raw) > maxAppCredentialSize {
		return nil, errors.New("verifier credential must be between 1 byte and 64 KiB")
	}
	return raw, nil
}
