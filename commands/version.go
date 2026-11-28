package commands

import (
	"fmt"

	"github.com/ariaservice/arianet-cli/pkg/version"
	"github.com/spf13/cobra"
)

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "version",
		Short:   "Print the CLI version",
		Example: "  arianet version",
		Run: func(cmd *cobra.Command, args []string) {
			fmt.Printf("arianet %s\n", version.Version)
			fmt.Printf("  commit:     %s\n", version.Commit)
			fmt.Printf("  built:      %s\n", version.BuildDate)
			fmt.Printf("  source:     https://github.com/ariaservice/arianet-cli\n")
		},
	}
}
