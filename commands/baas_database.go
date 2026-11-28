package commands

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// Tables, rows and the database's objects (schemas, extensions, enums,
// functions, triggers, views, roles, settings, import and export) through
// the console API (arianet-infra-tasks#1373). Every change answers the SQL
// that ran; reads need baas:projects:read, DDL and row changes
// baas:sql:execute, the database settings baas:projects:manage.

// cols is a column list from header, key pairs.
func cols(pairs ...string) []col {
	out := make([]col, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, col{header: pairs[i], key: pairs[i+1]})
	}
	return out
}

var (
	baasTableListCols = cols("Schema", "schema", "Name", "name", "Kind", "kind", "RLS", "rls_enabled", "Rows (est.)", "row_estimate",
		"Size", "size_bytes", "Realtime", "realtime", "Comment", "comment")
	baasColumnCols = cols("#", "position", "Name", "name", "Type", "type", "Nullable", "nullable", "Default", "default",
		"Primary key", "primary_key", "Unique", "unique", "Identity", "identity", "Comment", "comment")
	baasIndexCols = cols("Name", "name", "Method", "method", "Unique", "unique", "Primary", "primary", "Columns", "columns",
		"Where", "predicate", "Valid", "valid", "Size", "size_bytes", "Constraint", "constraint")
	baasPolicyCols = cols("Name", "name", "Command", "command", "Permissive", "permissive", "Roles", "roles",
		"Using", "using", "With check", "with_check")
)

// itemsOf is the objects of a JSON list.
func itemsOf(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, it := range list {
		if m, ok := it.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// printSubtable prints a titled table of a nested list, when it has items.
func printSubtable(p *printer.Printer, title string, v any, columns []col) {
	items := itemsOf(v)
	if len(items) == 0 {
		return
	}
	headers, rows := rowsOf(items, columns)
	p.TableAdvanced(title, headers, rows)
}

func renderTableDetail(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	printFields(p, data, cols("Schema", "schema", "Name", "name", "Kind", "kind", "RLS", "rls_enabled", "RLS forced", "rls_forced",
		"Rows (est.)", "row_estimate", "Size", "size_bytes", "Realtime", "realtime", "Primary key", "primary_key", "Comment", "comment"))
	printSubtable(p, "Columns", data["columns"], baasColumnCols)
	printSubtable(p, "Constraints", data["constraints"], cols("Name", "name", "Type", "type", "Definition", "definition"))
	printSubtable(p, "Indexes", data["indexes"], baasIndexCols)
	printSubtable(p, "Policies", data["policies"], baasPolicyCols)
	printSubtable(p, "Triggers", data["triggers"], cols("Name", "name", "Enabled", "enabled", "Definition", "definition"))
}

// renderRowPage prints a page of rows ({"columns", "rows": [[...]]}).
func renderRowPage(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	columns := itemsOf(data["columns"])
	headers := make([]string, len(columns))
	for i, c := range columns {
		headers[i] = str(c["name"])
	}
	list, _ := data["rows"].([]any)
	rows := make([][]string, 0, len(list))
	for _, it := range list {
		values, _ := it.([]any)
		row := make([]string, len(headers))
		for i := range row {
			if i < len(values) {
				row[i] = rowCell(values[i])
			}
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		printer.Info("No rows.")
	} else {
		p.Table(headers, rows)
	}
	count := cell(data["count"])
	if data["count_capped"] == true {
		count = "more than " + count
	}
	if data["count"] != nil {
		printer.Info(fmt.Sprintf("%s matching row(s).", count))
	}
	if n := data["affected"]; n != nil {
		printer.Info(fmt.Sprintf("%s row(s) affected.", cell(n)))
	}
}

// rowCell is a row value: NULL for null, JSON for objects and lists.
func rowCell(v any) string {
	switch v.(type) {
	case nil:
		return "NULL"
	case map[string]any, []any:
		b, _ := json.Marshal(v)
		return string(b)
	}
	return cell(v)
}

// parseColumnSpec reads a --column of tables create:
// name:type[:pk][:unique][:notnull][:identity][:default=<expression>].
func parseColumnSpec(spec string) (map[string]any, error) {
	rest, def, hasDefault := strings.Cut(spec, ":default=")
	parts := strings.Split(rest, ":")
	if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return nil, fmt.Errorf("--column %q: expected name:type[:pk][:unique][:notnull][:identity][:default=<expression>]", spec)
	}
	c := map[string]any{"name": strings.TrimSpace(parts[0]), "type": strings.TrimSpace(parts[1])}
	for _, m := range parts[2:] {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "pk", "primary", "primary_key":
			c["primary_key"] = true
		case "unique":
			c["unique"] = true
		case "notnull", "not_null", "required":
			c["nullable"] = false
		case "identity":
			c["identity"] = "by_default"
		case "":
		default:
			return nil, fmt.Errorf("--column %q: unknown modifier %q (pk, unique, notnull, identity, default=...)", spec, m)
		}
	}
	if hasDefault {
		c["default"] = def
	}
	return c, nil
}

func (p *product) baasTablesCmd() *cobra.Command {
	var columnSpecs []string
	create := p.command(endpoint{use: "create <project-id>", short: "Create a table (row level security on unless --rls=false)",
		method: http.MethodPost, path: "/projects/{0}/tables", nargs: 1, rawBody: true, done: "Table created.",
		example: `  arianet baas tables create 12 --name todos --column id:bigint:pk:identity --column title:text:notnull \
    --column done:boolean:default=false --column created_at:timestamptz:default=now()
  arianet baas tables create 12 --file table.json`,
		body: []bodyFlag{
			{"name", "name", "string", "table name", true},
			{"schema", "schema", "string", "schema (default public)", false},
			{"comment", "comment", "string", "table comment", false},
			{"rls", "rls_enabled", "bool", "turn row level security on (default true)", false},
		},
		prepare: func(_ []string, body map[string]any) (map[string]any, error) {
			if len(columnSpecs) == 0 {
				if body["columns"] == nil {
					return nil, fmt.Errorf("give the columns with --column name:type, or the whole table with --file")
				}
				return body, nil
			}
			list := []any{}
			for _, spec := range columnSpecs {
				c, err := parseColumnSpec(spec)
				if err != nil {
					return nil, err
				}
				list = append(list, c)
			}
			body["columns"] = list
			return body, nil
		}})
	create.Flags().StringArrayVar(&columnSpecs, "column", nil,
		"a column as name:type[:pk][:unique][:notnull][:identity][:default=<expression>] (repeatable)")

	columns := subgroup("columns", "Add, change or drop a table's columns", []string{"column"},
		p.command(endpoint{use: "add <project-id> <table>", short: "Add a column", method: http.MethodPost,
			path: "/projects/{0}/tables/{1}/columns", nargs: 2, tableArgs: []int{1}, rawBody: true, done: "Column added to {1}.",
			example: "  arianet baas tables columns add 12 todos --name owner --type uuid --references auth.users.id --on-delete cascade",
			body: []bodyFlag{
				{"name", "name", "string", "column name", true},
				{"type", "type", "string", "column type, e.g. text, bigint, uuid, timestamptz, jsonb", true},
				{"nullable", "nullable", "bool", "allow NULL (default true)", false},
				{"default", "default", "string", "default expression, e.g. now()", false},
				{"primary-key", "primary_key", "bool", "the table's primary key", false},
				{"unique", "unique", "bool", "unique values", false},
				{"identity", "identity", "string", "identity column: always or by_default", false},
				{"comment", "comment", "string", "column comment", false},
				{"check", "check", "string", "CHECK expression", false},
				{"ref-schema", "references.schema", "string", "schema of the referenced table", false},
				{"ref-table", "references.table", "string", "referenced table (a foreign key)", false},
				{"ref-column", "references.column", "string", "referenced column", false},
				{"on-delete", "references.on_delete", "string", "no_action, restrict, cascade, set_null or set_default", false},
				{"on-update", "references.on_update", "string", "no_action, restrict, cascade, set_null or set_default", false},
			}}),
		p.command(endpoint{use: "alter <project-id> <table> <column>", short: "Change a column: type, nullability, default, comment, name",
			method: http.MethodPatch, path: "/projects/{0}/tables/{1}/columns/{2}", nargs: 3, tableArgs: []int{1}, done: "Column {2} of {1} changed.",
			example: "  arianet baas tables columns alter 12 todos title --type varchar(200) --nullable=false",
			body: []bodyFlag{
				{"name", "name", "string", "new name", false},
				{"type", "type", "string", "new type", false},
				{"using", "using", "string", "USING expression for the type change", false},
				{"nullable", "nullable", "bool", "allow NULL", false},
				{"default", "default", "string", "new default expression", false},
				{"drop-default", "drop_default", "bool", "remove the default", false},
				{"comment", "comment", "string", `column comment ("" removes it)`, false},
			}}),
		p.command(endpoint{use: "drop <project-id> <table> <column>", aliases: []string{"rm"}, short: "Drop a column and its data",
			example: "  arianet baas tables columns drop 12 todos notes --yes", method: http.MethodDelete, path: "/projects/{0}/tables/{1}/columns/{2}", nargs: 3, tableArgs: []int{1},
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop what depends on it"}},
			confirm:   "Drop column {2} of {1} with its data?", done: "Column {2} dropped."}),
	)

	constraints := subgroup("constraints", "Add or drop foreign key, unique, check and primary key constraints", []string{"constraint"},
		p.command(endpoint{use: "add <project-id> <table>", short: "Add a constraint", method: http.MethodPost,
			path: "/projects/{0}/tables/{1}/constraints", nargs: 2, tableArgs: []int{1}, rawBody: true, done: "Constraint added to {1}.",
			example: `  arianet baas tables constraints add 12 todos --type unique --column owner,title
  arianet baas tables constraints add 12 todos --type foreign_key --column owner --ref-table profiles --ref-column id`,
			body: []bodyFlag{
				{"type", "type", "string", "foreign_key, unique, check or primary_key", true},
				{"name", "name", "string", "constraint name (default: generated)", false},
				{"column", "columns", "strings", "the constrained columns", false},
				{"check", "check", "string", "CHECK expression", false},
				{"ref-schema", "references.schema", "string", "schema of the referenced table", false},
				{"ref-table", "references.table", "string", "referenced table", false},
				{"ref-column", "references.columns", "strings", "referenced columns", false},
				{"on-delete", "references.on_delete", "string", "no_action, restrict, cascade, set_null or set_default", false},
				{"on-update", "references.on_update", "string", "no_action, restrict, cascade, set_null or set_default", false},
				{"not-valid", "not_valid", "bool", "do not check the existing rows", false},
			}}),
		p.command(endpoint{use: "drop <project-id> <table> <constraint>", aliases: []string{"rm"}, short: "Drop a constraint",
			example: "  arianet baas tables constraints drop 12 todos todos_owner_fkey --yes", method: http.MethodDelete, path: "/projects/{0}/tables/{1}/constraints/{2}", nargs: 3, tableArgs: []int{1},
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop what depends on it"}},
			confirm:   "Drop constraint {2} of {1}?", done: "Constraint {2} dropped."}),
	)

	indexes := subgroup("indexes", "List, create or drop a table's indexes", []string{"index"},
		p.command(endpoint{use: "list <project-id> <table>", aliases: []string{"ls"}, short: "List a table's indexes", example: "  arianet baas tables indexes list 12 todos", method: http.MethodGet,
			path: "/projects/{0}/tables/{1}/indexes", nargs: 2, tableArgs: []int{1}, cols: baasIndexCols}),
		p.command(endpoint{use: "create <project-id> <table>", short: "Create an index", method: http.MethodPost,
			path: "/projects/{0}/tables/{1}/indexes", nargs: 2, tableArgs: []int{1}, rawBody: true, done: "Index created on {1}.",
			example: "  arianet baas tables indexes create 12 todos --column owner,created_at --concurrently",
			body: []bodyFlag{
				{"column", "columns", "named", "indexed columns, in order", true},
				{"name", "name", "string", "index name (default: generated)", false},
				{"method", "method", "string", "btree, hash, gin, gist, brin or spgist", false},
				{"unique", "unique", "bool", "a unique index", false},
				{"where", "where", "string", "partial index predicate", false},
				{"concurrently", "concurrently", "bool", "build without locking writes", false},
			}}),
		p.command(endpoint{use: "drop <project-id> <table> <index>", aliases: []string{"rm"}, short: "Drop an index",
			example: "  arianet baas tables indexes drop 12 todos todos_owner_created_at_idx --concurrently --yes", method: http.MethodDelete, path: "/projects/{0}/tables/{1}/indexes/{2}", nargs: 3, tableArgs: []int{1},
			boolQuery: []queryFlag{{"concurrently", "concurrently", "drop without locking writes"}},
			confirm:   "Drop index {2} of {1}?", done: "Index {2} dropped."}),
	)

	rls := subgroup("rls", "Turn a table's row level security on or off", nil,
		p.command(endpoint{use: "enable <project-id> <table>", aliases: []string{"on"}, short: "Turn row level security on",
			example: "  arianet baas tables rls enable 12 todos", method: http.MethodPut, path: "/projects/{0}/tables/{1}/rls", nargs: 2, tableArgs: []int{1}, fixed: map[string]any{"enabled": true},
			body: []bodyFlag{{"force", "force", "bool", "also for the table's owner", false}}, done: "Row level security of {1} is on."}),
		p.command(endpoint{use: "disable <project-id> <table>", aliases: []string{"off"}, short: "Turn row level security off (every role reads everything it is granted)",
			example: "  arianet baas tables rls disable 12 todos --yes", method: http.MethodPut, path: "/projects/{0}/tables/{1}/rls", nargs: 2, tableArgs: []int{1}, fixed: map[string]any{"enabled": false},
			confirm: "Turn row level security of {1} off? Its policies stop applying.", done: "Row level security of {1} is off."}),
	)

	policies := subgroup("policies", "Create or drop a table's row level security policies", []string{"policy"},
		p.command(endpoint{use: "create <project-id> <table>", short: "Create a policy (USING and WITH CHECK are SQL expressions)",
			method: http.MethodPost, path: "/projects/{0}/tables/{1}/policies", nargs: 2, tableArgs: []int{1}, done: "Policy created on {1}.",
			example: `  arianet baas tables policies create 12 todos --name "own rows" --command ALL --role authenticated \
    --using "owner = auth.uid()" --with-check "owner = auth.uid()"`,
			body: []bodyFlag{
				{"name", "name", "string", "policy name", true},
				{"command", "command", "string", "ALL, SELECT, INSERT, UPDATE or DELETE (default ALL)", false},
				{"permissive", "permissive", "bool", "permissive (default) or, with --permissive=false, restrictive", false},
				{"role", "roles", "strings", "roles it applies to (default public)", false},
				{"using", "using", "string", "USING expression", false},
				{"with-check", "with_check", "string", "WITH CHECK expression", false},
			}}),
		p.command(endpoint{use: "drop <project-id> <table> <policy>", aliases: []string{"rm"}, short: "Drop a policy",
			example: "  arianet baas tables policies drop 12 todos 'owners read' --yes", method: http.MethodDelete, path: "/projects/{0}/tables/{1}/policies/{2}", nargs: 3, tableArgs: []int{1},
			confirm: "Drop policy {2} of {1}?", done: "Policy {2} dropped."}),
	)

	rows := subgroup("rows", "Read and change a table's rows", []string{"row"},
		p.command(endpoint{use: "list <project-id> <table>", aliases: []string{"ls"}, short: "Show a page of rows", method: http.MethodGet,
			path: "/projects/{0}/tables/{1}/rows", nargs: 2, tableArgs: []int{1}, render: renderRowPage,
			example: `  arianet baas tables rows list 12 todos --limit 20 --order created_at.desc --filter 'done.eq.false'`,
			query: []queryFlag{{"limit", "limit", "rows per page"}, {"offset", "offset", "skip this many rows"},
				{"order", "order", "order, e.g. created_at.desc"}, {"filter", "filter", "filter, e.g. done.eq.false"}}}),
		p.command(endpoint{use: "insert <project-id> <table>", short: "Insert rows (at most 100)", method: http.MethodPost,
			path: "/projects/{0}/tables/{1}/rows", nargs: 2, tableArgs: []int{1}, rawBody: true, done: "Rows inserted into {1}.",
			example: `  arianet baas tables rows insert 12 todos --row '{"title":"milk"}' --row '{"title":"bread"}'`,
			body:    []bodyFlag{{"row", "rows", "jsons", "a row as a JSON object", false}}}),
		p.command(endpoint{use: "update <project-id> <table>", short: "Change one row, named by its whole primary key", method: http.MethodPatch,
			path: "/projects/{0}/tables/{1}/rows", nargs: 2, tableArgs: []int{1}, done: "Row of {1} changed.",
			example: `  arianet baas tables rows update 12 todos --key '{"id":1}' --set '{"done":true}'`,
			body: []bodyFlag{
				{"key", "key", "json", "the primary key as a JSON object", true},
				{"set", "values", "json", "the new values as a JSON object", true},
			}}),
		p.command(endpoint{use: "delete <project-id> <table>", aliases: []string{"rm"}, short: "Delete rows named by their primary keys (at most 100)",
			method: http.MethodDelete, path: "/projects/{0}/tables/{1}/rows", nargs: 2, tableArgs: []int{1},
			example: `  arianet baas tables rows delete 12 todos --key '{"id":1}' --key '{"id":2}'`,
			body:    []bodyFlag{{"key", "keys", "jsons", "a primary key as a JSON object", true}},
			confirm: "Delete these rows of {1}?", done: "Rows of {1} deleted."}),
	)

	return subgroup("tables", "Create, change and drop tables, their columns, indexes, policies and rows", []string{"table"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List a schema's tables and views", example: "  arianet baas tables list 12\n  arianet baas tables list 12 --schema app", method: http.MethodGet,
			path: "/projects/{0}/tables", nargs: 1, cols: baasTableListCols, query: []queryFlag{{"schema", "schema", "schema (default public)"}}}),
		p.command(endpoint{use: "get <project-id> <table>", aliases: []string{"show"}, short: "Show a table: columns, constraints, indexes, policies, triggers",
			example: "  arianet baas tables get 12 todos\n  arianet baas tables get 12 app.orders -o json", method: http.MethodGet, path: "/projects/{0}/tables/{1}", nargs: 2, tableArgs: []int{1}, render: renderTableDetail}),
		create,
		p.command(endpoint{use: "alter <project-id> <table>", short: "Change a table's comment, row level security or name", method: http.MethodPatch,
			path: "/projects/{0}/tables/{1}", nargs: 2, tableArgs: []int{1}, done: "Table {1} changed.",
			example: "  arianet baas tables alter 12 todos --name tasks --comment 'what to do'",
			body: []bodyFlag{
				{"name", "name", "string", "new name", false},
				{"comment", "comment", "string", `table comment ("" removes it)`, false},
				{"rls", "rls_enabled", "bool", "row level security on or off", false},
			}}),
		p.command(endpoint{use: "drop <project-id> <table>", aliases: []string{"rm", "delete"}, short: "Drop a table and its data",
			example: "  arianet baas tables drop 12 todos --yes\n  arianet baas tables drop 12 app.orders --cascade --yes", method: http.MethodDelete, path: "/projects/{0}/tables/{1}", nargs: 2, tableArgs: []int{1},
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop what depends on it"}},
			confirm:   "Drop table {1} with all its rows?", done: "Table {1} dropped."}),
		columns, constraints, indexes, rls, policies, rows,
		p.command(endpoint{use: "schemas <project-id>", short: "List the schemas tables can be in", example: "  arianet baas tables schemas 12", method: http.MethodGet,
			path: "/projects/{0}/schemas", nargs: 1, cols: cols("Name", "name", "Yours", "owned", "Platform", "platform")}),
		p.command(endpoint{use: "column-types <project-id>", short: "List your enum types, for a column's type", example: "  arianet baas tables column-types 12", method: http.MethodGet,
			path: "/projects/{0}/column-types", nargs: 1, render: func(p *printer.Printer, obj map[string]any) {
				data, _ := obj["data"].(map[string]any)
				printSubtable(p, "Enum types", data["enums"], cols("Schema", "schema", "Name", "name", "Values", "values"))
				if len(itemsOf(data["enums"])) == 0 {
					printer.Info("No enum types.")
				}
			}}),
	)
}

// ─── the database: settings, objects, import and export ──────────────────────

var baasSQLDDLNote = "Answers with the SQL that ran."

func renderDatabaseSettings(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	printFields(p, data, cols("Plan", "plan", "SSL enforced", "ssl_enforced", "Network restricted", "network.restricted",
		"Allowed networks", "network.allowed_cidrs", "Statement timeout (ms)", "statement_timeout_ms", "Max connections", "max_connections",
		"Size", "size"))
	conn, _ := data["connection"].(map[string]any)
	rows := [][]string{}
	for _, name := range []string{"direct", "pooler"} {
		c, ok := conn[name].(map[string]any)
		if !ok || c["available"] != true {
			continue
		}
		rows = append(rows, []string{name, cell(c["host"]), cell(c["port"]), cell(c["database"]), cell(c["user"]), cell(c["sslmode"]), cell(c["uri"])})
	}
	if len(rows) > 0 {
		p.TableAdvanced("Connections (the password: arianet baas keys reveal <id> database)",
			[]string{"Kind", "Host", "Port", "Database", "User", "SSL mode", "URI"}, rows)
	}
}

func (p *product) baasDatabaseCmds() []*cobra.Command {
	settings := p.command(endpoint{use: "settings <project-id>", short: "Show the connection strings, SSL, allowed networks, timeout and size",
		example: "  arianet baas db settings 12", method: http.MethodGet, path: "/projects/{0}/database/settings", nargs: 1, render: renderDatabaseSettings})

	ssl := subgroup("ssl", "Require SSL on the external database endpoint, or allow plain connections", nil,
		p.command(endpoint{use: "enforce <project-id>", aliases: []string{"on"}, short: "Refuse connections without SSL", example: "  arianet baas db ssl enforce 12", method: http.MethodPut,
			path: "/projects/{0}/database/ssl", nargs: 1, fixed: map[string]any{"enforced": true}, done: "SSL is required for project #{0}."}),
		p.command(endpoint{use: "allow-plain <project-id>", aliases: []string{"off"}, short: "Accept connections without SSL too", example: "  arianet baas db ssl allow-plain 12 --yes", method: http.MethodPut,
			path: "/projects/{0}/database/ssl", nargs: 1, fixed: map[string]any{"enforced": false},
			confirm: "Accept unencrypted database connections to project #{0}?", done: "SSL is optional for project #{0}."}),
	)

	var cidrs []string
	var anyAddress bool
	network := &cobra.Command{
		Use:   "network [project-id]",
		Short: "Set the networks allowed to reach the external database endpoint (--any: every address)",
		Example: `  arianet baas db network 12 --allow 203.0.113.0/24 --allow 198.51.100.7/32
  arianet baas db network 12 --any`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			list := splitList(cidrs)
			if anyAddress == (len(list) > 0) {
				return fmt.Errorf("give the allowed networks with --allow, or --any for every address")
			}
			return p.sendChange(http.MethodPut, "/projects/"+args[0]+"/database/network", map[string]any{"allowed_cidrs": list},
				fmt.Sprintf("Allowed networks of project #%s updated.", args[0]))
		},
	}
	network.Flags().StringArrayVar(&cidrs, "allow", nil, "an allowed network in CIDR notation (repeatable, or comma separated)")
	network.Flags().BoolVar(&anyAddress, "any", false, "allow every address (no restriction)")

	password := subgroup("password", "The direct database login's password", nil,
		p.command(endpoint{use: "reset <project-id>", short: "Give the database login a new password, shown once (connections with the old one stop)",
			method: http.MethodPost, path: "/projects/{0}/database/password/reset", nargs: 1, done: "Database password of project #{0} reset; it is shown only this once:",
			example: "  arianet baas db password reset 12 --confirm abcdefghij0123456789",
			body:    []bodyFlag{{"confirm", "confirm", "string", "the project's ref, typed to confirm", true}}}),
	)

	schemas := subgroup("schemas", "List, create or drop schemas", []string{"schema"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the schemas with counts, and which the REST API serves",
			example: "  arianet baas db schemas list 12", method: http.MethodGet, path: "/projects/{0}/database/schemas", nargs: 1,
			cols: cols("Name", "name", "Owner", "owner", "Yours", "owned", "Protected", "protected", "Served by API", "exposed",
				"API usage", "api_usage", "Tables", "tables", "Views", "views", "Functions", "functions", "Comment", "comment")}),
		p.command(endpoint{use: "create <project-id> <name>", short: "Create a schema. " + baasSQLDDLNote, method: http.MethodPost,
			path: "/projects/{0}/database/schemas", nargs: 2, done: "Schema created.",
			example: "  arianet baas db schemas create 12 app --grant-api-roles",
			body: []bodyFlag{
				{"comment", "comment", "string", "schema comment", false},
				{"grant-api-roles", "grant_api_roles", "bool", "give anon, authenticated and service_role what they have in public", false},
			},
			prepare: argField(1, "name")}),
		p.command(endpoint{use: "drop <project-id> <schema>", aliases: []string{"rm"}, short: "Drop a schema (public and the platform's are protected)",
			example: "  arianet baas db schemas drop 12 app --cascade --yes", method: http.MethodDelete, path: "/projects/{0}/database/schemas/{1}", nargs: 2,
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop every object in it"}},
			confirm:   "Drop schema {1}?", done: "Schema {1} dropped."}),
	)

	extensions := subgroup("extensions", "List, enable or disable PostgreSQL extensions", []string{"extension", "ext"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the extensions on offer and their state",
			example: "  arianet baas db extensions list 12", method: http.MethodGet, path: "/projects/{0}/database/extensions", nargs: 1,
			cols: cols("Name", "name", "Enabled", "enabled", "Version", "installed_version", "Default version", "default_version",
				"Schema", "schema", "Category", "category", "Description", "description")}),
		p.command(endpoint{use: "enable <project-id> <name>", short: "Enable an extension (into the extensions schema)", example: "  arianet baas db extensions enable 12 pg_trgm", method: http.MethodPost,
			path: "/projects/{0}/database/extensions/{1}/enable", nargs: 2, done: "Extension {1} enabled."}),
		p.command(endpoint{use: "disable <project-id> <name>", short: "Disable an extension", example: "  arianet baas db extensions disable 12 pg_trgm --yes", method: http.MethodPost,
			path: "/projects/{0}/database/extensions/{1}/disable", nargs: 2,
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop what depends on it"}},
			confirm:   "Disable extension {1}? What uses it stops working.", done: "Extension {1} disabled."}),
	)

	enums := subgroup("enums", "List, create, change or drop enumerated types", []string{"enum"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List a schema's enumerated types", example: "  arianet baas db enums list 12 --schema public", method: http.MethodGet,
			path: "/projects/{0}/database/enums", nargs: 1, query: []queryFlag{{"schema", "schema", "schema (default public)"}},
			cols: cols("Schema", "schema", "Name", "name", "Values", "values", "Yours", "owned", "Comment", "comment")}),
		p.command(endpoint{use: "create <project-id> <name>", short: "Create an enumerated type", method: http.MethodPost,
			path: "/projects/{0}/database/enums", nargs: 2, done: "Type created.",
			example: "  arianet baas db enums create 12 status --value draft,published,archived",
			body: []bodyFlag{
				{"value", "values", "strings", "the values, in order", true},
				{"schema", "schema", "string", "schema (default public)", false},
				{"comment", "comment", "string", "type comment", false},
			},
			prepare: argField(1, "name")}),
		p.command(endpoint{use: "add-value <project-id> <type> <value>", short: "Add a value (at the end, or --before / --after another)",
			example: "  arianet baas db enums add-value 12 status review --after draft", method: http.MethodPost, path: "/projects/{0}/database/enums/{1}/values", nargs: 3, tableArgs: []int{1}, done: "Value added to {1}.",
			body: []bodyFlag{
				{"before", "before", "string", "put it before this value", false},
				{"after", "after", "string", "put it after this value", false},
			},
			prepare: argField(2, "value")}),
		p.command(endpoint{use: "rename-value <project-id> <type> <value> <new-name>", short: "Rename a value", example: "  arianet baas db enums rename-value 12 status archived retired", method: http.MethodPut,
			path: "/projects/{0}/database/enums/{1}/values/{2}", nargs: 4, tableArgs: []int{1}, done: "Value {2} of {1} renamed to {3}.",
			prepare: argField(3, "name")}),
		p.command(endpoint{use: "drop <project-id> <type>", aliases: []string{"rm"}, short: "Drop an enumerated type", example: "  arianet baas db enums drop 12 status --yes", method: http.MethodDelete,
			path: "/projects/{0}/database/enums/{1}", nargs: 2, tableArgs: []int{1},
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop the columns that use it"}},
			confirm:   "Drop type {1}?", done: "Type {1} dropped."}),
	)

	var fnArgs []string
	var fnBodyFile string
	fnCreate := p.command(endpoint{use: "create <project-id> <name>", short: "Create a function in sql or plpgsql", method: http.MethodPost,
		path: "/projects/{0}/database/functions", nargs: 2, rawBody: true, done: "Function created.",
		example: `  arianet baas db functions create 12 open_todos --returns 'setof todos' --language sql \
    --body 'select * from todos where not done' --behavior stable
  arianet baas db functions create 12 add --arg a:int --arg b:int --returns int --language sql --body 'select a + b'`,
		body: []bodyFlag{
			{"returns", "returns", "string", "return type, e.g. int, setof todos, trigger, void", true},
			{"language", "language", "string", "sql or plpgsql", true},
			{"body", "body", "string", "the function body", false},
			{"schema", "schema", "string", "schema (default public)", false},
			{"returns-set", "returns_set", "bool", "returns a set of rows", false},
			{"behavior", "behavior", "string", "volatile, stable or immutable", false},
			{"security-definer", "security_definer", "bool", "run with the owner's rights", false},
			{"search-path", "search_path", "strings", "the function's search_path", false},
			{"or-replace", "or_replace", "bool", "replace a function with the same arguments", false},
			{"comment", "comment", "string", "function comment", false},
		},
		prepare: func(args []string, body map[string]any) (map[string]any, error) {
			body["name"] = args[1]
			return functionBody(body, fnArgs, fnBodyFile)
		}})
	fnCreate.Flags().StringArrayVar(&fnArgs, "arg", nil, "an argument as [name]:type[:in|out|inout|variadic][:default=<expression>] (repeatable)")
	fnCreate.Flags().StringVar(&fnBodyFile, "body-file", "", "read the function body from this file (- for standard input)")
	functions := subgroup("functions", "List, create or drop SQL functions (callable at /rest/v1/rpc/<name>)", []string{"function", "fn"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List a schema's functions", example: "  arianet baas db functions list 12 --schema public", method: http.MethodGet,
			path: "/projects/{0}/database/functions", nargs: 1, query: []queryFlag{{"schema", "schema", "schema (default public)"}},
			cols: cols("OID", "oid", "Schema", "schema", "Name", "name", "Kind", "kind", "Arguments", "arguments", "Returns", "returns",
				"Language", "language", "Security definer", "security_definer", "Volatility", "volatility", "API may call", "api_execute")}),
		fnCreate,
		p.command(endpoint{use: "drop <project-id> <oid>", aliases: []string{"rm"}, short: "Drop a function, named by its OID (db functions list)",
			example: "  arianet baas db functions drop 12 16842 --yes", method: http.MethodDelete, path: "/projects/{0}/database/functions/{1}", nargs: 2,
			boolQuery: []queryFlag{{"cascade", "cascade", "also drop what depends on it"}},
			confirm:   "Drop function #{1}?", done: "Function #{1} dropped."}),
	)

	triggers := subgroup("triggers", "List, create, enable, disable or drop triggers", []string{"trigger"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the triggers on a schema's tables", example: "  arianet baas db triggers list 12 --schema public", method: http.MethodGet,
			path: "/projects/{0}/database/triggers", nargs: 1, query: []queryFlag{{"schema", "schema", "schema (default public)"}},
			cols: cols("Schema", "schema", "Table", "table", "Name", "name", "Enabled", "enabled", "Timing", "timing", "Events", "events",
				"Orientation", "orientation", "Function", "function_name")}),
		p.command(endpoint{use: "create <project-id> <table> <name>", short: "Create a trigger that calls a trigger function",
			method: http.MethodPost, path: "/projects/{0}/database/triggers", nargs: 3, tableArgs: []int{1}, done: "Trigger created.",
			example: "  arianet baas db triggers create 12 todos set_updated --timing BEFORE --event UPDATE --function touch_updated_at",
			body: []bodyFlag{
				{"timing", "timing", "string", "BEFORE, AFTER or INSTEAD OF", true},
				{"event", "events", "strings", "INSERT, UPDATE, DELETE or TRUNCATE", true},
				{"function", "function_name", "string", "the trigger function", true},
				{"function-schema", "function_schema", "string", "the trigger function's schema (default public)", false},
				{"update-column", "update_columns", "strings", "only on updates of these columns", false},
				{"orientation", "orientation", "string", "ROW (default) or STATEMENT", false},
				{"when", "when", "string", "WHEN condition", false},
			},
			prepare: func(args []string, body map[string]any) (map[string]any, error) {
				body["schema"], body["table"], _ = strings.Cut(args[1], ".")
				body["name"] = args[2]
				return body, nil
			}}),
		p.command(endpoint{use: "enable <project-id> <table> <trigger>", short: "Enable a trigger", example: "  arianet baas db triggers enable 12 todos set_updated", method: http.MethodPut,
			path: "/projects/{0}/database/triggers/{1}/{2}", nargs: 3, tableArgs: []int{1}, fixed: map[string]any{"enabled": true},
			done: "Trigger {2} on {1} enabled."}),
		p.command(endpoint{use: "disable <project-id> <table> <trigger>", short: "Disable a trigger", example: "  arianet baas db triggers disable 12 todos set_updated", method: http.MethodPut,
			path: "/projects/{0}/database/triggers/{1}/{2}", nargs: 3, tableArgs: []int{1}, fixed: map[string]any{"enabled": false},
			done: "Trigger {2} on {1} disabled."}),
		p.command(endpoint{use: "drop <project-id> <table> <trigger>", aliases: []string{"rm"}, short: "Drop a trigger", example: "  arianet baas db triggers drop 12 todos set_updated --yes", method: http.MethodDelete,
			path: "/projects/{0}/database/triggers/{1}/{2}", nargs: 3, tableArgs: []int{1},
			confirm: "Drop trigger {2} on {1}?", done: "Trigger {2} dropped."}),
	)

	views := subgroup("views", "List, create, refresh or drop views and materialized views", []string{"view"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List a schema's views", example: "  arianet baas db views list 12 --schema public", method: http.MethodGet,
			path: "/projects/{0}/database/views", nargs: 1, query: []queryFlag{{"schema", "schema", "schema (default public)"}},
			cols: cols("Schema", "schema", "Name", "name", "Kind", "kind", "Security invoker", "security_invoker", "Populated", "populated",
				"Columns", "columns", "Size", "size_bytes", "Comment", "comment")}),
		p.command(endpoint{use: "create <project-id> <name>", short: "Create a view or materialized view from one SELECT", method: http.MethodPost,
			path: "/projects/{0}/database/views", nargs: 2, done: "View created.",
			example: "  arianet baas db views create 12 open_todos --query 'select * from todos where not done' --security-invoker",
			body: []bodyFlag{
				{"query", "query", "string", "the SELECT", true},
				{"schema", "schema", "string", "schema (default public)", false},
				{"materialized", "materialized", "bool", "a materialized view", false},
				{"security-invoker", "security_invoker", "bool", "check the caller's rights (row level security applies)", false},
				{"with-data", "with_data", "bool", "fill a materialized view now", false},
				{"or-replace", "or_replace", "bool", "replace a view with the same name", false},
				{"comment", "comment", "string", "view comment", false},
			},
			prepare: argField(1, "name")}),
		p.baasViewPreviewCmd(),
		p.command(endpoint{use: "refresh <project-id> <view>", short: "Refresh a materialized view", example: "  arianet baas db views refresh 12 daily_totals --concurrently", method: http.MethodPost,
			path: "/projects/{0}/database/views/{1}/refresh", nargs: 2, tableArgs: []int{1}, done: "View {1} refreshed.",
			body: []bodyFlag{{"concurrently", "concurrently", "bool", "stay readable meanwhile (needs a unique index)", false}}}),
		p.command(endpoint{use: "security <project-id> <view>", short: "Turn a view's security_invoker on or off", method: http.MethodPut,
			path: "/projects/{0}/database/views/{1}/security", nargs: 2, tableArgs: []int{1}, done: "Security of view {1} changed.",
			example: "  arianet baas db views security 12 open_todos --invoker=true",
			body:    []bodyFlag{{"invoker", "security_invoker", "bool", "check the caller's rights", true}}}),
		p.command(endpoint{use: "drop <project-id> <view>", aliases: []string{"rm"}, short: "Drop a view", example: "  arianet baas db views drop 12 open_todos --yes\n  arianet baas db views drop 12 daily_totals --materialized --yes", method: http.MethodDelete,
			path: "/projects/{0}/database/views/{1}", nargs: 2, tableArgs: []int{1},
			boolQuery: []queryFlag{{"materialized", "materialized", "it is a materialized view"}, {"cascade", "cascade", "also drop what depends on it"}},
			confirm:   "Drop view {1}?", done: "View {1} dropped."}),
	)

	apiSchemas := subgroup("api-schemas", "Show or set the schemas the REST API serves", []string{"exposed-schemas"},
		p.command(endpoint{use: "get <project-id>", aliases: []string{"show"}, short: "Show the schemas the REST API serves (the default first)",
			example: "  arianet baas db api-schemas get 12", method: http.MethodGet, path: "/projects/{0}/database/api-settings", nargs: 1,
			cols: cols("Schemas", "exposed_schemas", "REST URL", "rest_url", "At most", "max_exposed_schemas")}),
		p.command(endpoint{use: "set <project-id>", short: "Set the schemas the REST API serves (1-20, the default first); the REST runtime restarts",
			method: http.MethodPut, path: "/projects/{0}/database/api-settings", nargs: 1, done: "Schemas served by the REST API of project #{0} updated.",
			example: "  arianet baas db api-schemas set 12 --schema public,app",
			body:    []bodyFlag{{"schema", "exposed_schemas", "strings", "the served schemas, the default first", true}}}),
	)

	return []*cobra.Command{
		settings, ssl, network, password, schemas, extensions, enums, functions, triggers, views, apiSchemas,
		p.command(endpoint{use: "roles <project-id>", short: "List the API roles and your database roles", example: "  arianet baas db roles 12", method: http.MethodGet,
			path: "/projects/{0}/database/roles", nargs: 1,
			cols: cols("Name", "name", "Purpose", "purpose", "Can log in", "can_login", "Bypasses RLS", "bypass_rls", "Member of", "member_of",
				"Connection limit", "connection_limit", "Current", "current")}),
		p.command(endpoint{use: "api-docs <project-id>", short: "Show the REST API reference: every table, view and function it serves (-o json for all of it)",
			example: "  arianet baas db api-docs 12\n  arianet baas db api-docs 12 -o json > api.json", method: http.MethodGet, path: "/projects/{0}/database/api-docs", nargs: 1, render: func(p *printer.Printer, obj map[string]any) {
				data, _ := obj["data"].(map[string]any)
				printFields(p, data, cols("Endpoint", "endpoint", "REST URL", "rest_url"))
				for _, s := range itemsOf(data["schemas"]) {
					printSubtable(p, "Schema "+str(s["name"]), s["tables"], cols("Name", "name", "Kind", "kind", "anon", "anon", "authenticated", "authenticated"))
				}
				printSubtable(p, "Functions", data["functions"], cols("Schema", "schema", "Name", "name", "Arguments", "arguments", "Returns", "returns"))
				printer.Info("Add -o json for the columns, relations and examples.")
			}}),
		p.command(endpoint{use: "diagram <project-id>", short: "Show a schema's tables and foreign keys (-o json for the columns)",
			example: "  arianet baas db diagram 12 --schema public", method: http.MethodGet, path: "/projects/{0}/database/diagram", nargs: 1, query: []queryFlag{{"schema", "schema", "schema (default public)"}},
			render: func(p *printer.Printer, obj map[string]any) {
				data, _ := obj["data"].(map[string]any)
				printSubtable(p, "Tables", data["tables"], cols("Schema", "schema", "Name", "name", "Kind", "kind", "Columns", "columns"))
				printSubtable(p, "Relations", data["relations"], cols("From", "source", "Columns", "source_columns", "To", "target",
					"Referenced", "target_columns", "Constraint", "constraint"))
			}}),
		p.baasExportCmd(),
		p.baasImportCmd(),
		p.command(endpoint{use: "import-limits <project-id>", short: "Show how much one CSV import takes on the project's plan",
			example: "  arianet baas db import-limits 12", method: http.MethodGet, path: "/projects/{0}/database/import", nargs: 1, cols: cols("Max rows", "max_rows", "Max bytes", "max_bytes")}),
	}
}

// argField sends the argument at index (the project ID is 0) as the body
// field the API takes it in, e.g. a new schema's name.
func argField(index int, field string) func([]string, map[string]any) (map[string]any, error) {
	return func(args []string, body map[string]any) (map[string]any, error) {
		body[field] = strings.TrimSpace(args[index])
		return body, nil
	}
}

func (p *product) baasViewPreviewCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "preview [project-id] <select>",
		Short:   "Run one SELECT read-only and show its first 20 rows (what a view would show)",
		Example: "  arianet baas db views preview 12 'select * from todos where not done'",
		Args:    projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Post("/projects/"+args[0]+"/database/views/preview", map[string]any{"query": args[1]}, &raw); err != nil {
				handleSQLError(err)
				return nil
			}
			var out struct {
				Data baasSQLResult `json:"data"`
			}
			if jsonMode() || json.Unmarshal(raw, &out) != nil {
				printRawJSON(raw)
				return nil
			}
			printSQLResult(&out.Data)
			return nil
		},
	}
}

// functionBody turns db functions create's --arg values
// ([name]:type[:mode][:default=<expr>]) into args and --body-file into body.
func functionBody(body map[string]any, argSpecs []string, bodyFile string) (map[string]any, error) {
	if len(argSpecs) > 0 {
		list := []any{}
		for _, spec := range argSpecs {
			rest, def, hasDefault := strings.Cut(spec, ":default=")
			parts := strings.Split(rest, ":")
			if len(parts) < 2 || strings.TrimSpace(parts[1]) == "" {
				return nil, fmt.Errorf("--arg %q: expected [name]:type[:in|out|inout|variadic][:default=<expression>]", spec)
			}
			a := map[string]any{"name": strings.TrimSpace(parts[0]), "type": strings.TrimSpace(parts[1])}
			if len(parts) > 2 {
				a["mode"] = strings.ToLower(strings.TrimSpace(parts[2]))
			}
			if hasDefault {
				a["default"] = def
			}
			list = append(list, a)
		}
		body["args"] = list
	}
	if bodyFile != "" {
		if body["body"] != nil {
			return nil, fmt.Errorf("give --body or --body-file, not both")
		}
		b, err := readFileOrStdin(bodyFile)
		if err != nil {
			return nil, err
		}
		body["body"] = string(b)
	}
	if body["body"] == nil {
		return nil, fmt.Errorf("--body or --body-file is required")
	}
	return body, nil
}

// readFileOrStdin reads a file, or standard input for "-".
func readFileOrStdin(name string) ([]byte, error) {
	if name == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(expandHome(name))
}

// sendChange sends one JSON request and reports its answer like the
// endpoint commands.
func (p *product) sendChange(method, path string, body any, done string) error {
	cc := p.client()
	if cc == nil {
		return nil
	}
	var raw json.RawMessage
	var err error
	switch method {
	case http.MethodPost:
		err = cc.Post(path, body, &raw)
	case http.MethodPut:
		err = cc.Put(path, body, &raw)
	case http.MethodPatch:
		err = cc.Patch(path, body, &raw)
	case http.MethodDelete:
		err = cc.Delete(path, nil, body, &raw)
	default:
		return fmt.Errorf("unsupported method %s", method)
	}
	if err != nil {
		handleAPIError(err)
		return nil
	}
	p.reportChange(cc, raw, done, waitFlags{})
	return nil
}

// downloadTo streams a download into local ("-": standard output) through a
// temporary file renamed at the end, so a failed download leaves nothing.
func downloadTo(local string, fetch func(w io.Writer) (int64, error)) (int64, error) {
	if local == "-" {
		return fetch(os.Stdout)
	}
	tmp, err := os.CreateTemp(filepath.Dir(local), ".arianet-download-*")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	n, err := fetch(tmp)
	if cerr := tmp.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		return n, err
	}
	return n, os.Rename(tmp.Name(), local)
}

func (p *product) baasExportCmd() *cobra.Command {
	var table, query, name, out string
	cmd := &cobra.Command{
		Use:   "export [project-id]",
		Short: "Download a table, or the rows of one SELECT, as CSV",
		Example: `  arianet baas db export 12 --table todos --out todos.csv
  arianet baas db export 12 --query 'select id, title from todos where done' > done.csv`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			if (table == "") == (query == "") {
				return fmt.Errorf("give --table or --query")
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			path := "/projects/" + args[0] + "/database/export"
			n, err := downloadTo(out, func(w io.Writer) (int64, error) {
				if table != "" {
					return cc.Download(path, url.Values{"table": {qualifiedTable(table)}}, w)
				}
				body := map[string]any{"query": query}
				if name != "" {
					body["name"] = name
				}
				return cc.DownloadWith(http.MethodPost, path, nil, body, w)
			})
			if err != nil {
				handleAPIError(err)
				return nil
			}
			if out != "-" {
				fmt.Fprintf(os.Stderr, "Exported %d bytes to %s.\n", n, out)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&table, "table", "", "the table to export (schema.table; public when no schema)")
	cmd.Flags().StringVar(&query, "query", "", "a SELECT whose rows to export (read-only)")
	cmd.Flags().StringVar(&name, "name", "", "file name the service suggests for a query export")
	cmd.Flags().StringVar(&out, "out", "-", "write the CSV to this file (- for standard output)")
	return cmd
}

func (p *product) baasImportCmd() *cobra.Command {
	var columns []string
	var noHeader bool
	var delimiter string
	cmd := &cobra.Command{
		Use:   "import [project-id] <table> <file.csv>",
		Short: "Import a CSV file into a table in one transaction (a refused row rolls everything back)",
		Long: `Import a CSV file into a table. By default the first line names the columns; with
--no-header give the table column of each CSV column, in order, with --column (an empty name
skips that CSV column). An empty field is NULL. The plan caps the rows and bytes of one import
(arianet baas db import-limits).`,
		Example: `  arianet baas db import 12 todos todos.csv
  arianet baas db import 12 todos data.csv --no-header --column title,done --delimiter ';'`,
		Args: projectArgsRange(2, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 2, 2)
			if err != nil {
				return err
			}
			schema, table, _ := strings.Cut(qualifiedTable(args[1]), ".")
			data, err := readFileOrStdin(args[2])
			if err != nil {
				return err
			}
			cols := splitList(columns)
			if len(cols) == 0 {
				if noHeader {
					return fmt.Errorf("--no-header needs --column")
				}
				r := csv.NewReader(strings.NewReader(string(data)))
				if delimiter != "" {
					r.Comma = []rune(delimiter)[0]
				}
				header, err := r.Read()
				if err != nil {
					return fmt.Errorf("%s: reading the header line: %w", args[2], err)
				}
				for _, h := range header {
					cols = append(cols, strings.TrimSpace(strings.TrimPrefix(h, "\xef\xbb\xbf")))
				}
			}
			body := map[string]any{"schema": schema, "table": table, "columns": cols, "header": !noHeader, "csv": string(data)}
			if delimiter != "" {
				body["delimiter"] = delimiter
			}
			return p.sendChange(http.MethodPost, "/projects/"+args[0]+"/database/import", body, fmt.Sprintf("Imported %s into %s.%s.", args[2], schema, table))
		},
	}
	cmd.Flags().StringArrayVar(&columns, "column", nil, "the table column of each CSV column, in order (default: the header line)")
	cmd.Flags().BoolVar(&noHeader, "no-header", false, "the first line is data, not column names")
	cmd.Flags().StringVar(&delimiter, "delimiter", "", "field delimiter, one character (default ,)")
	return cmd
}
