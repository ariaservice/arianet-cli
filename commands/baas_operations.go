package commands

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// The project's operations: workspace move, operations list, connection
// details, the idle pause, backups and point-in-time restore, reports,
// saved SQL snippets and the logs explorer's queries
// (arianet-infra-tasks#1373).

var baasActionCols = cols("ID", "id", "Command", "command", "State", "state", "Progress", "progress", "Started", "started_at",
	"Finished", "finished_at", "Error", "error")

func renderConnect(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	printFields(p, data, cols("Endpoint", "endpoint", "REST", "rest_url", "Auth", "auth_url", "Storage", "storage_url"))
	if keys, ok := data["keys"].(map[string]any); ok && len(keys) > 0 {
		printFields(p, keys, nil)
	}
	if db, ok := data["database"].(map[string]any); ok {
		p.TableAdvanced("Direct database connection (password: arianet baas keys reveal <id> database)", []string{"Field", "Value"},
			[][]string{{"Host", cell(db["host"])}, {"Port", cell(db["port"])}, {"Database", cell(db["database"])}, {"User", cell(db["user"])},
				{"SSL mode", cell(db["sslmode"])}, {"Pool mode", cell(db["pool_mode"])}, {"URI", cell(db["uri"])}})
	}
	printer.Info("Add -o json for the code snippets.")
}

// renderSections prints an object's scalar fields, then each nested
// object's scalar fields under its name (lists are left to -o json).
func renderSections(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	scalars := map[string]any{}
	names := []string{}
	for k, v := range data {
		switch v.(type) {
		case map[string]any:
			names = append(names, k)
		case []any:
		default:
			scalars[k] = v
		}
	}
	if len(scalars) > 0 {
		printFields(p, scalars, nil)
	}
	sort.Strings(names)
	for _, name := range names {
		m := data[name].(map[string]any)
		rows := [][]string{}
		keys := make([]string, 0, len(m))
		for k, v := range m {
			if _, isList := v.([]any); !isList {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			rows = append(rows, []string{strings.ReplaceAll(k, "_", " "), cell(m[k])})
		}
		if len(rows) > 0 {
			p.TableAdvanced(strings.ReplaceAll(name, "_", " "), []string{"Field", "Value"}, rows)
		}
	}
	printer.Info("Add -o json for the series behind the charts.")
}

// baasProjectExtraCmds join the projects group.
func (p *product) baasProjectExtraCmds() []*cobra.Command {
	return []*cobra.Command{
		p.command(endpoint{use: "move <project-id>", short: "Move a project to another workspace of your account (0: none)", method: http.MethodPut,
			path: "/projects/{0}/workspace", nargs: 1, done: "Project #{0} moved.",
			example: "  arianet baas projects move 12 --workspace 3",
			body:    []bodyFlag{{"workspace", "workspace_id", "int", "the workspace ID (0: no workspace)", true}}}),
		p.command(endpoint{use: "actions <project-id>", short: "List the project's operations", example: "  arianet baas projects actions 12 --limit 10", method: http.MethodGet,
			path: "/projects/{0}/actions", nargs: 1, cols: baasActionCols, query: []queryFlag{{"limit", "limit", "at most this many"}}}),
		p.command(endpoint{use: "connect <project-id>", short: "Show the endpoint, key previews and the direct database connection",
			example: "  arianet baas projects connect 12", method: http.MethodGet, path: "/projects/{0}/connect", nargs: 1, render: renderConnect}),
		p.command(endpoint{use: "pause-schedule <project-id>", aliases: []string{"idle"}, short: "Show when an idle project pauses",
			example: "  arianet baas projects pause-schedule 12", method: http.MethodGet, path: "/projects/{0}/settings/pause", nargs: 1,
			cols: cols("Pauses when idle", "pauses_when_idle", "After idle (s)", "after_idle_seconds", "Last request", "last_request_at",
				"Pauses at", "pauses_at", "State", "state", "Wakes on a request", "wakeable")}),
	}
}

// ─── backups ─────────────────────────────────────────────────────────────────

var baasBackupCols = cols("ID", "id", "Kind", "kind", "Status", "status", "Bytes", "bytes", "Started", "started_at", "Finished", "finished_at",
	"Expires", "expires_at", "Error", "error_code")

func renderBackups(p *printer.Printer, obj map[string]any) {
	items := itemsOf(obj["data"])
	if len(items) == 0 {
		printer.Info("No backup yet.")
	} else {
		headers, rows := rowsOf(items, baasBackupCols)
		p.Table(headers, rows)
	}
	if policy, ok := obj["policy"].(map[string]any); ok {
		printFields(p, policy, cols("Backups available", "available", "Kept (days)", "retention_days", "Manual backups at most", "max_manual",
			"Daily at (UTC)", "daily_at_utc", "Point-in-time restore", "pitr"))
	}
}

func (p *product) baasBackupsCmd() *cobra.Command {
	return subgroup("backups", "Backups of the project's database, restore and point-in-time restore", []string{"backup"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the backups and the plan's backup policy", example: "  arianet baas backups list 12", method: http.MethodGet,
			path: "/projects/{0}/backups", nargs: 1, render: renderBackups}),
		p.command(endpoint{use: "create <project-id>", short: "Make a manual backup now", example: "  arianet baas backups create 12 --wait", method: http.MethodPost,
			path: "/projects/{0}/backups", nargs: 1, done: "Backup of project #{0} started."}),
		p.baasBackupDownloadCmd(),
		p.command(endpoint{use: "restore <project-id> <backup-id>", short: "Restore a backup into the project (traffic paused, a safety backup first)",
			method: http.MethodPost, path: "/projects/{0}/backups/{1}/restore", nargs: 2, done: "Restore of backup #{1} into project #{0} started.",
			example: "  arianet baas backups restore 12 40 --confirm abcdefghij0123456789 --wait",
			body:    []bodyFlag{{"confirm", "confirm", "string", "the project's ref, typed to confirm (arianet baas projects get)", true}}}),
		p.command(endpoint{use: "pitr <project-id>", aliases: []string{"restore-to"}, short: "Restore the project to a point in time (paid plans)",
			method: http.MethodPost, path: "/projects/{0}/backups/pitr", nargs: 1, done: "Point-in-time restore of project #{0} started.",
			example: "  arianet baas backups pitr 12 --to 2026-11-28T09:30:00Z --confirm abcdefghij0123456789 --wait",
			body: []bodyFlag{
				{"to", "target_time", "string", "the moment to go back to (RFC 3339, e.g. 2026-11-28T09:30:00Z)", true},
				{"confirm", "confirm", "string", "the project's ref, typed to confirm", true},
			}}),
	)
}

func (p *product) baasBackupDownloadCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "download [project-id] <backup-id> [local-file]",
		Short:   "Download a ready backup (a custom-format dump pg_restore reads; - for standard output)",
		Example: "  arianet baas backups download 12 40 shop.dump\n  pg_restore --list shop.dump",
		Args:    projectArgsRange(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 2)
			if err != nil {
				return err
			}
			if !digitsOnly.MatchString(args[1]) {
				return fmt.Errorf("invalid backup ID %q: expected a number (arianet baas backups list)", args[1])
			}
			local := fmt.Sprintf("project-%s-backup-%s.dump", args[0], args[1])
			if len(args) == 3 {
				local = args[2]
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			n, err := downloadTo(local, func(w io.Writer) (int64, error) {
				return cc.Download("/projects/"+args[0]+"/backups/"+args[1]+"/download", nil, w)
			})
			if err != nil {
				handleAPIError(err)
				return nil
			}
			if local != "-" {
				fmt.Fprintf(os.Stderr, "Downloaded backup #%s to %s (%d bytes).\n", args[1], local, n)
			}
			return nil
		},
	}
}

// ─── reports, snippets, saved log queries ────────────────────────────────────

func (p *product) baasReportsCmd() *cobra.Command {
	return p.command(endpoint{use: "reports <project-id>", aliases: []string{"report"}, short: "Show the API, auth, storage and database report over a range",
		method: http.MethodGet, path: "/projects/{0}/reports", nargs: 1, render: renderSections,
		example: "  arianet baas reports 12 --range 7d\n  arianet baas reports 12 -o json",
		query:   []queryFlag{{"range", "range", "1h, 24h (default), 7d or 30d"}}})
}

func (p *product) baasSnippetsCmd() *cobra.Command {
	var createFile, updateFile string
	queryFrom := func(file *string) func([]string, map[string]any) (map[string]any, error) {
		return func(_ []string, body map[string]any) (map[string]any, error) {
			if *file != "" {
				b, err := readFileOrStdin(*file)
				if err != nil {
					return nil, err
				}
				body["query"] = string(b)
			}
			return body, nil
		}
	}
	snippetBody := func(required bool) []bodyFlag {
		return []bodyFlag{
			{"name", "name", "string", "snippet name", required},
			{"query", "query", "string", "the SQL (or --file)", false},
		}
	}
	create := p.command(endpoint{use: "create <project-id>", short: "Save a SQL snippet", method: http.MethodPost,
		path: "/projects/{0}/sql/snippets", nargs: 1, body: snippetBody(true), done: "Snippet saved.", prepare: queryFrom(&createFile),
		example: "  arianet baas snippets create 12 --name 'open todos' --query 'select * from todos where not done'"})
	create.Flags().StringVarP(&createFile, "file", "f", "", "read the SQL from this file (- for standard input)")
	update := p.command(endpoint{use: "update <project-id> <snippet-id>", short: "Change a snippet (give both its name and SQL)", example: "  arianet baas snippets update 12 5 --name 'open todos' --file ./open-todos.sql", method: http.MethodPut,
		path: "/projects/{0}/sql/snippets/{1}", nargs: 2, body: snippetBody(true), done: "Snippet #{1} changed.", prepare: queryFrom(&updateFile)})
	update.Flags().StringVarP(&updateFile, "file", "f", "", "read the SQL from this file (- for standard input)")
	return subgroup("snippets", "SQL snippets saved with the project (the SQL editor's)", []string{"snippet"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the saved snippets", example: "  arianet baas snippets list 12", method: http.MethodGet,
			path: "/projects/{0}/sql/snippets", nargs: 1, cols: cols("ID", "id", "Name", "name", "Query", "query", "Updated", "updated_at")}),
		create, update,
		p.command(endpoint{use: "delete <project-id> <snippet-id>", aliases: []string{"rm"}, short: "Delete a snippet", example: "  arianet baas snippets delete 12 5 --yes", method: http.MethodDelete,
			path: "/projects/{0}/sql/snippets/{1}", nargs: 2, confirm: "Delete snippet #{1}?", done: "Snippet #{1} deleted."}),
	)
}

// baasLogsExtraCmds join the logs command.
func (p *product) baasLogsExtraCmds() []*cobra.Command {
	queries := subgroup("queries", "Saved logs explorer queries", []string{"query"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the saved queries", example: "  arianet baas logs queries list 12", method: http.MethodGet,
			path: "/projects/{0}/logs/queries", nargs: 1, cols: cols("ID", "id", "Name", "name", "Filters", "filters", "Updated", "updated_at")}),
		p.command(endpoint{use: "save <project-id>", aliases: []string{"create"}, short: "Save a query", method: http.MethodPost,
			path: "/projects/{0}/logs/queries", nargs: 1, done: "Query saved.",
			example: `  arianet baas logs queries save 12 --name "auth errors" --filters '{"source":"auth","status":"5"}'`,
			body: []bodyFlag{
				{"name", "name", "string", "query name", true},
				{"filters", "filters", "json", "the filters as a JSON object (source, level, method, q, status...)", false},
			}}),
		p.command(endpoint{use: "delete <project-id> <query-id>", aliases: []string{"rm"}, short: "Delete a saved query", example: "  arianet baas logs queries delete 12 4 --yes", method: http.MethodDelete,
			path: "/projects/{0}/logs/queries/{1}", nargs: 2, confirm: "Delete saved query #{1}?", done: "Query #{1} deleted."}),
	)
	return []*cobra.Command{
		p.command(endpoint{use: "get <project-id> <log-id>", aliases: []string{"show"}, short: "Show one log record", example: "  arianet baas logs get 12 9f2b7c", method: http.MethodGet,
			path: "/projects/{0}/logs/{1}", nargs: 2}),
		queries,
	}
}
