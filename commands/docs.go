package commands

import (
	"fmt"
	"os"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/docgen"
	"github.com/spf13/cobra"
)

// The hidden docs command group writes the command reference of the
// documentation site from this command tree (arianet-infra-tasks#1373) and
// checks that every command has the help the reference needs. The release
// workflow runs gen; CI runs check.

func newDocsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:    "docs",
		Short:  "Generate and check the CLI command reference (for maintainers)",
		Hidden: true,
	}

	var out, format, locale, overview string
	gen := &cobra.Command{
		Use:   "gen",
		Short: "Write the command reference as Markdown pages",
		Long: `Write the command reference: one page per top-level command plus index.md,
with every command's usage, help, flags, examples and token scopes. The
output only changes when a command does.`,
		Example: `  arianet docs gen --out docs/cli-reference --locale fa
  arianet docs gen --out i18n/en/docusaurus-plugin-content-docs/current/cli-reference --locale en`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if format != "docusaurus" {
				return fmt.Errorf("unknown --format %q (supported: docusaurus)", format)
			}
			names, err := docgen.Write(rootCmd, out, docgen.Options{Locale: locale, OverviewLink: overview})
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "Wrote %d pages to %s\n", len(names), out)
			return nil
		},
	}
	gen.Flags().StringVar(&out, "out", "", "directory to write the pages into")
	gen.Flags().StringVar(&format, "format", "docusaurus", "page format: docusaurus (MDX with front matter)")
	gen.Flags().StringVar(&locale, "locale", "en", "language of the intro and labels: fa or en (the command help stays as the CLI has it)")
	gen.Flags().StringVar(&overview, "overview-link", "../cli.md", "link to the hand-written CLI page, relative to --out")
	_ = gen.MarkFlagRequired("out")

	check := &cobra.Command{
		Use:     "check",
		Short:   "Fail when a command has no Short description or a leaf command no Example",
		Example: "  arianet docs check",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			problems := docgen.Check(rootCmd)
			if len(problems) == 0 {
				fmt.Println("Every command has a description and every leaf command an example.")
				return nil
			}
			return &exitError{code: 1, msg: fmt.Sprintf("%d commands lack help:\n  %s", len(problems), strings.Join(problems, "\n  "))}
		},
	}
	cmd.AddCommand(gen, check)
	return cmd
}
