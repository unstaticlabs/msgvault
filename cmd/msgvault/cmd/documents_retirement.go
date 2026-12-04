package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newLegacyDocumentsCmd(open func(context.Context) (*store.Store, func(), error)) *cobra.Command {
	parent := &cobra.Command{Use: "documents", Short: "Manage archived document text"}
	var retireYes bool
	retire := &cobra.Command{
		Use:   "retire <profile-id>",
		Short: "Retire one archived document extraction profile",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !retireYes {
				return errors.New("document profile retirement requires --yes")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			archive, cleanup, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			changed, err := archive.RetireLegacyOCRProfile(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if !changed {
				return errors.New("document extraction profile was not found or is already retired")
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Retired document extraction profile %s.\n", textutil.SanitizeTerminal(args[0])); err != nil {
				return fmt.Errorf("write document retirement result: %w", err)
			}
			return nil
		},
	}
	retire.Flags().BoolVar(&retireYes, "yes", false, "Confirm the profile retirement")

	var hash string
	var purgeYes bool
	purge := &cobra.Command{
		Use:   "purge-derived",
		Short: "Delete archived document derivatives for one exact attachment hash",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !purgeYes {
				return errors.New("document derivative purge requires --yes")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			archive, cleanup, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			removed, err := archive.PurgeLegacyOCRByHash(cmd.Context(), hash)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Purged %d extraction(s) and %d current head(s) for document %s.\n", removed, removed, hash); err != nil {
				return fmt.Errorf("write document purge result: %w", err)
			}
			return nil
		},
	}
	purge.Flags().StringVar(&hash, "hash", "", "Exact lowercase attachment SHA-256")
	purge.Flags().BoolVar(&purgeYes, "yes", false, "Confirm permanent deletion of local document derivatives")
	_ = purge.MarkFlagRequired("hash")
	parent.AddCommand(retire, purge)
	return parent
}

func init() {
	rootCmd.AddCommand(newLegacyDocumentsCmd(func(ctx context.Context) (*store.Store, func(), error) {
		return openInitializedStoreForInvocation(ctx, invocationFromContext(ctx))
	}))
}
