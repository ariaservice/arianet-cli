package commands

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ariaservice/arianet-cli/internal/docgen"
	"github.com/ariaservice/arianet-cli/internal/update"
	"github.com/ariaservice/arianet-cli/pkg/version"
)

// TokenAccessURL is where a token's access is changed (the token itself stays the same).
const TokenAccessURL = "https://panel.ariaservice.net/users/api-tokens"

// refusedLookup bounds the release lookup a refusal may make (the cache answers at once).
const refusedLookup = 1500 * time.Millisecond

// refusalContext is what a refused call's hints are made from; package variables so tests set them.
var (
	refusedArgs    = func() []string { return os.Args[1:] }
	refusedNewerFn = func() string {
		if os.Getenv(update.EnvDisable) != "" {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), refusedLookup)
		defer cancel()
		if rel := defaultChecker().NewerFor(ctx, version.Version); rel != nil {
			return rel.Version
		}
		return ""
	}
)

// refusedHints explains a call the platform refused for want of access: which token scopes the
// command needs, that the same token's access can be changed (no new token, so whatever uses it
// keeps working), and, when a newer CLI is out, to upgrade first: an old CLI may call an address
// the platform no longer serves and be refused for it.
func refusedHints() []string {
	var hints []string
	if newer := refusedNewerFn(); newer != "" {
		hints = append(hints, fmt.Sprintf(
			"arianet v%s is out (this is v%s): an older version may call an address the platform no longer serves. Run `arianet upgrade` first, then try again.",
			strings.TrimPrefix(newer, "v"), strings.TrimPrefix(version.Version, "v")))
	}
	if cmd, scopes := commandScopes(rootCmd, refusedArgs()); scopes != "" {
		hints = append(hints, fmt.Sprintf("`%s` needs a token with: %s", cmd, scopes))
	} else {
		hints = append(hints, "Your token may lack the scope this command needs: `--help` on the command names it.")
	}
	hints = append(hints,
		"No new token is needed: at "+TokenAccessURL+" choose «تغییر دسترسی» (Change access) on this token and add the service. "+
			"The token stays the same, so everything that uses it keeps working.",
		"A limited token made before a service gained a command does not have it, unless it holds the whole service («همهٔ کارها»), which includes later commands.",
	)
	return hints
}

// commandScopes finds the command the arguments name and the token scopes its nearest ancestor
// documents (docgen.AnnotationScopes).
func commandScopes(root *cobra.Command, args []string) (string, string) {
	cmd, _, err := root.Find(args)
	if err != nil || cmd == nil {
		return "", ""
	}
	for c := cmd; c != nil; c = c.Parent() {
		if s := strings.TrimSpace(c.Annotations[docgen.AnnotationScopes]); s != "" {
			return cmd.CommandPath(), s
		}
	}
	return cmd.CommandPath(), ""
}
