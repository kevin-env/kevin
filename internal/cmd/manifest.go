package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/kevin-env/kevin/internal/plugins/source/ocisrc"
)

// pluginManifestCommand publishes indexes over independently pushed packages.
func pluginManifestCommand(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "manifest",
		Short: "Publish multi-platform plugin manifests",
	}
	cmd.AddCommand(pluginManifestCreateCommand(opts))
	return cmd
}

func pluginManifestCreateCommand(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "create <oci-ref> <source-ref>...",
		Short: "Publish an OCI index over existing platform packages",
		Long: "create publishes a multi-platform OCI image index directly to oci-ref. " +
			"Each source must name an already-pushed package tag or digest in the same " +
			"registry and repository as oci-ref, with a different supported platform. " +
			"Platforms are read from the OCI configs written by plugin push. " +
			"All sources are checked before the destination tag is changed. " +
			"No local manifest state is created and no package layers are downloaded.",
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.ran = true
			result, err := ocisrc.CreateManifest(cmd.Context(), args[0], args[1:])
			if err != nil {
				return err
			}
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s@%s (index)\n", args[0], result.Digest); err != nil {
				return fmt.Errorf("cmd: manifest create: %w", err)
			}
			return nil
		},
	}
}
