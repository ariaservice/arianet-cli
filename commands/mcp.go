package commands

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/config"
	"github.com/ariaservice/arianet-cli/internal/docgen"
	"github.com/ariaservice/arianet-cli/internal/mcp"
	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/version"
	"github.com/spf13/cobra"
)

// mcpCaller sends the MCP server's API calls with the configured token.
// The client is made on the first call, so the server starts (and the
// local tools work) without a token; API tools then report how to set one.
type mcpCaller struct {
	once   sync.Once
	client *api.Client
	err    error
}

func (c *mcpCaller) get() (*api.Client, error) {
	c.once.Do(func() { c.client, c.err = requireAuth() })
	return c.client, c.err
}

func (c *mcpCaller) Call(ctx context.Context, p catalog.Product, region string, req api.RawRequest) (*api.RawResponse, error) {
	client, err := c.get()
	if err != nil {
		return nil, err
	}
	return client.Product(p.Prefix, region).Raw(ctx, req)
}

func (c *mcpCaller) BaseURL() string {
	if cfg != nil && cfg.APIURL != "" {
		return cfg.APIURL
	}
	return config.DefaultAPIURL
}

func newMCPCmd() *cobra.Command {
	var (
		products string
		readOnly bool
		confirm  string
		tools    string
		dir      string
	)
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the Arianet MCP server (stdio) for AI tools and MCP clients",
		Long: `Run a Model Context Protocol server on stdin/stdout. An MCP client starts it and gets one tool per
operation of every Arianet API (VPS, Cloud, bare metal, hosting, SMS, BaaS, wallet, invoices, SSH keys,
firewalls, API tokens), generated from the published OpenAPI descriptions, plus analyze, plan, deploy,
status, logs, rollback and connect-git for whole apps.

It uses the API token configured for the CLI (arianet configure, ARIANET_TOKEN or --token): the
token's scopes decide what the client can do, and every call is in your activity log.

Safety: read tools run at once. Anything that creates, changes or deletes needs your confirmation,
and anything that costs money shows the price first and needs your explicit yes. With a client that
supports MCP elicitation you are asked directly; otherwise the tool answers with the exact action and
a one-time token the model must send back after you approve. Secrets in answers are redacted.

Add it to an MCP client as a stdio server with the command "arianet" and the argument "mcp".`,
		Example: `  arianet mcp
  arianet mcp --products baas,cloud
  arianet mcp --read-only
  arianet mcp --tools meta`,
		Args:        cobra.NoArgs,
		Annotations: map[string]string{docgen.AnnotationScopes: "the scope of each tool it calls (named in the tool's description); the token's scopes decide what the client may do"},
		RunE: func(cmd *cobra.Command, args []string) error {
			cat, err := catalog.Load()
			if err != nil {
				return err
			}
			var list []string
			for _, p := range strings.Split(products, ",") {
				if p = strings.TrimSpace(p); p != "" {
					list = append(list, p)
				}
			}
			if dir == "" {
				dir, _ = os.Getwd()
			}
			secrets := ""
			if d, err := config.Dir(); err == nil {
				secrets = filepath.Join(d, "mcp-secrets")
			}
			srv, err := mcp.New(cat, &mcpCaller{}, mcp.Options{
				Products:   list,
				ReadOnly:   readOnly,
				Confirm:    confirm,
				Tools:      tools,
				Dir:        dir,
				SecretsDir: secrets,
				Version:    version.Version,
				Log:        os.Stderr,
			})
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil && ctx.Err() == nil {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&products, "products", "", "serve only these products' API tools, comma separated: "+strings.Join(mcpProductKeys(), ", "))
	cmd.Flags().BoolVar(&readOnly, "read-only", false, "serve only tools that change nothing")
	cmd.Flags().StringVar(&confirm, "confirm", "auto", "how changes are confirmed: auto (elicitation when the client supports it, else a token), elicitation or token")
	cmd.Flags().StringVar(&tools, "tools", "meta", "meta (default: search_api, describe_api and call_api reach every API operation in a few KiB) or all (one tool per API operation, ~500 tools)")
	cmd.Flags().StringVar(&dir, "dir", "", "project directory the app tools work in (default: the current directory)")
	return cmd
}

func mcpProductKeys() []string {
	cat, err := catalog.Load()
	if err != nil {
		return nil
	}
	keys := make([]string, 0, len(cat.Products))
	for _, p := range cat.Products {
		keys = append(keys, p.Key)
	}
	return keys
}
