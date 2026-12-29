package commands

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// A site server's environment variables (arianet-infra-tasks#5796,
// baas-service docs/ssr.md): the API keeps them sealed and only shows names
// and digests; PUT merges, DELETE removes one or all.

var baasSiteEnvCols = cols("Name", "name", "Digest (SHA-256)", "digest", "Updated", "updated_at")

// The service's limits (siterrt.ValidEnvName, docs/ssr.md), checked here
// so a bad name is reported before anything is sent.
const (
	maxSiteEnvVars       = 200
	maxSiteEnvValueBytes = 64 << 10
	maxSiteEnvTotalBytes = 512 << 10
)

var siteEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// siteEnvReserved are set by the site runtime itself.
var siteEnvReserved = map[string]bool{"PORT": true, "HOSTNAME": true, "HOST": true, "NODE_ENV": true, "HOME": true,
	"NODE_OPTIONS": true, "NODE_PATH": true, "NODE_EXTRA_CA_CERTS": true, "PATH": true, "TMPDIR": true,
	"LD_PRELOAD": true, "LD_LIBRARY_PATH": true}

func validateSiteEnvName(name string) error {
	upper := strings.ToUpper(name)
	switch {
	case !siteEnvName.MatchString(name):
		return fmt.Errorf("invalid variable name %q: letters, digits and _, not starting with a digit, at most 128", name)
	case strings.HasPrefix(upper, "ARIANET_"), strings.HasPrefix(upper, "BAAS_"), strings.HasPrefix(upper, "NPM_"):
		return fmt.Errorf("%s is reserved: ARIANET_*, BAAS_* and NPM_* are the platform's (ARIANET_BAAS_URL and ARIANET_BAAS_ANON_KEY are set for you)", name)
	case siteEnvReserved[upper]:
		return fmt.Errorf("%s is set by the site runtime and cannot be changed", name)
	}
	return nil
}

func sitePathEnv(id, site string) string { return sitePath(id, site) + "/env" }

func (p *product) baasSiteEnvCmd() *cobra.Command {
	var site string
	// siteOf resolves --site (default: the project's only site).
	siteOf := func(id string) (*api.CloudClient, string, error) {
		cc := p.client()
		if cc == nil {
			return nil, "", nil
		}
		name, err := resolveSite(cc, id, site)
		if err != nil {
			return nil, "", siteErr(err)
		}
		return cc, name, nil
	}

	list := &cobra.Command{
		Use:     "list [project-id] [--site <name>]",
		Aliases: []string{"ls"},
		Short:   "List a site server's environment variables (names and digests, never values)",
		Example: "  arianet baas sites env list 12 --site shop\n  arianet baas sites env list          # the linked project's only site",
		Args:    projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			cc, name, err := siteOf(args[0])
			if cc == nil {
				return err
			}
			var raw json.RawMessage
			if err := cc.Get(sitePathEnv(args[0], name), nil, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			printAnswer(raw, baasSiteEnvCols)
			return nil
		},
	}

	var fromFile string
	set := &cobra.Command{
		Use:   "set [project-id] [NAME=VALUE...] [--from-file .env] [--site <name>]",
		Short: "Create or replace environment variables of a site's server (the others are kept)",
		Long: `Create or replace environment variables of a site's server: give NAME=VALUE pairs, a
--from-file of NAME=VALUE lines (a .env file: # comments, export and quotes allowed), or both (the
arguments win). The other variables are kept. Values are sealed and never shown again: list shows
each name with its value's SHA-256. The server restarts with them.

Names are letters, digits and _, not starting with a digit; ARIANET_*, BAAS_*, NPM_* and what the
runtime sets (PORT, HOSTNAME, NODE_ENV, NODE_OPTIONS, PATH, ...) are refused. At most 200
variables, 64 KiB a value and 512 KiB together. ARIANET_BAAS_URL and ARIANET_BAAS_ANON_KEY are set
for every site server. Needs a plan with site servers and the baas:sites:manage scope.`,
		Example: `  arianet baas sites env set 12 --site shop DATABASE_URL=postgres://... SESSION_SECRET=s3cr3t
  arianet baas sites env set --site shop --from-file .env.production`,
		Args: projectArgsRange(0, -1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, -1)
			if err != nil {
				return err
			}
			var pairs [][2]string
			if fromFile != "" {
				if pairs, err = readEnvFile(fromFile); err != nil {
					return err
				}
			}
			for _, a := range args[1:] {
				n, v, ok := strings.Cut(a, "=")
				if !ok {
					return fmt.Errorf("%q is not NAME=VALUE", a)
				}
				pairs = append(pairs, [2]string{strings.TrimSpace(n), v})
			}
			if len(pairs) == 0 {
				return fmt.Errorf("no variables given: pass NAME=VALUE or --from-file <file>")
			}
			env := map[string]string{}
			total := 0
			for _, pv := range pairs {
				if err := validateSiteEnvName(pv[0]); err != nil {
					return err
				}
				if len(pv[1]) > maxSiteEnvValueBytes {
					return fmt.Errorf("the value of %s is %d bytes; at most %d are allowed", pv[0], len(pv[1]), maxSiteEnvValueBytes)
				}
				env[pv[0]] = pv[1]
			}
			for k, v := range env {
				total += len(k) + len(v)
			}
			if len(env) > maxSiteEnvVars {
				return fmt.Errorf("%d variables given; a site server has at most %d", len(env), maxSiteEnvVars)
			}
			if total > maxSiteEnvTotalBytes {
				return fmt.Errorf("the variables are %d bytes together; at most %d are allowed", total, maxSiteEnvTotalBytes)
			}
			cc, name, err := siteOf(args[0])
			if cc == nil {
				return err
			}
			var raw json.RawMessage
			if err := cc.Put(sitePathEnv(args[0], name), map[string]any{"env": env}, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printRawJSON(raw)
				return nil
			}
			names := make([]string, 0, len(env))
			for k := range env {
				names = append(names, k)
			}
			sort.Strings(names)
			printer.Success(fmt.Sprintf("Set %d variable(s) of site %s: %s. Its server restarts with them.", len(names), name, strings.Join(names, ", ")))
			printAnswer(raw, baasSiteEnvCols)
			return nil
		},
	}
	set.Flags().StringVar(&fromFile, "from-file", "", "read NAME=VALUE lines from this file (.env format)")

	unset := &cobra.Command{
		Use:     "unset [project-id] <NAME>... [--site <name>]",
		Aliases: []string{"delete", "rm"},
		Short:   "Remove environment variables of a site's server",
		Example: "  arianet baas sites env unset 12 SESSION_SECRET --site shop --yes",
		Args:    projectArgsRange(1, -1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, -1)
			if err != nil {
				return err
			}
			names := args[1:]
			for _, n := range names {
				if !siteEnvName.MatchString(n) {
					return fmt.Errorf("invalid variable name %q", n)
				}
			}
			cc, name, err := siteOf(args[0])
			if cc == nil {
				return err
			}
			yes, _ := cmd.Flags().GetBool("yes")
			if !yes && !confirm(fmt.Sprintf("Remove %s from the server of site %s?", strings.Join(names, ", "), name)) {
				printer.Info("Cancelled.")
				return nil
			}
			for _, n := range names {
				if err := cc.Delete(sitePathEnv(args[0], name)+"/"+url.PathEscape(n), nil, nil, nil); err != nil {
					handleAPIError(err)
					return nil
				}
			}
			if jsonMode() {
				printer.New(cfg.Output).PrintJSON(map[string]any{"site": name, "deleted": names})
				return nil
			}
			printer.Success(fmt.Sprintf("Removed %d variable(s) of site %s: %s.", len(names), name, strings.Join(names, ", ")))
			return nil
		},
	}
	unset.Flags().BoolP("yes", "y", false, "skip the confirmation prompt")

	clear := &cobra.Command{
		Use:     "clear [project-id] [--site <name>]",
		Short:   "Remove every environment variable of a site's server",
		Example: "  arianet baas sites env clear 12 --site shop --yes",
		Args:    projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			cc, name, err := siteOf(args[0])
			if cc == nil {
				return err
			}
			yes, _ := cmd.Flags().GetBool("yes")
			if !yes && !confirm(fmt.Sprintf("Remove every environment variable of the server of site %s?", name)) {
				printer.Info("Cancelled.")
				return nil
			}
			if err := cc.Delete(sitePathEnv(args[0], name), nil, nil, nil); err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() {
				printer.New(cfg.Output).PrintJSON(map[string]any{"site": name, "deleted": "all"})
				return nil
			}
			printer.Success(fmt.Sprintf("Removed every environment variable of site %s.", name))
			return nil
		},
	}
	clear.Flags().BoolP("yes", "y", false, "skip the confirmation prompt")

	cmd := subgroup("env", "Environment variables of a site's server (runtime node): names and digests, never values", []string{"environment"},
		list, set, unset, clear)
	cmd.PersistentFlags().StringVar(&site, "site", "", "the site (default: the project's only site)")
	return cmd
}
