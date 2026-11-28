package commands

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// Realtime, Cron jobs, queues, Database Webhooks and the Vault
// (arianet-infra-tasks#1373). Reads need baas:projects:read; cron, queue
// and webhook changes baas:sql:execute; the Vault baas:keys:manage.

// fetchData GETs path and returns its "data" (an object or a list).
func (p *product) fetchData(path string, query url.Values) (any, bool) {
	cc := p.client()
	if cc == nil {
		return nil, false
	}
	var out struct {
		Data any `json:"data"`
	}
	if err := cc.Get(path, query, &out); err != nil {
		handleAPIError(err)
		return nil, false
	}
	return out.Data, true
}

// mergeOver sets the fields of change over base, object fields merged
// field by field.
func mergeOver(base, change map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range change {
		if cm, ok := v.(map[string]any); ok {
			if bm, ok := out[k].(map[string]any); ok {
				out[k] = mergeOver(bm, cm)
				continue
			}
		}
		out[k] = v
	}
	return out
}

// pick is the fields of obj named by keys that it has.
func pick(obj map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := obj[k]; ok && v != nil {
			out[k] = v
		}
	}
	return out
}

// updateFromCurrent is the prepare of a PUT that replaces an object: the
// current object (read by current) with the flags given over it.
func updateFromCurrent(current func(args []string) (map[string]any, error), writable ...string) func([]string, map[string]any) (map[string]any, error) {
	return func(args []string, body map[string]any) (map[string]any, error) {
		cur, err := current(args)
		if err != nil {
			return nil, err
		}
		return mergeOver(pick(cur, writable...), body), nil
	}
}

// ─── realtime ────────────────────────────────────────────────────────────────

func renderRealtime(p *printer.Printer, obj map[string]any) {
	data, _ := obj["data"].(map[string]any)
	if data == nil {
		data = obj
	}
	printFields(p, data, cols("URL", "url", "WebSocket", "websocket_url", "Broadcast", "broadcast_url", "Publication", "publication", "Limits", "limits"))
	tables, _ := data["tables"].([]any)
	if len(tables) == 0 {
		printer.Info("No table sends its changes yet: arianet baas realtime enable <table>")
		return
	}
	if items := itemsOf(tables); len(items) > 0 {
		printSubtable(p, "Tables with Postgres Changes", tables, cols("Schema", "schema", "Name", "name", "Old records", "old_records"))
		return
	}
	printer.Info("Tables with Postgres Changes: " + cell(tables))
}

func (p *product) baasRealtimeCmd() *cobra.Command {
	return subgroup("realtime", "The realtime endpoint and the tables whose changes it sends", nil,
		p.command(endpoint{use: "info <project-id>", aliases: []string{"get", "show"}, short: "Show the realtime URLs, limits and the tables enabled",
			example: "  arianet baas realtime info 12", method: http.MethodGet, path: "/projects/{0}/realtime", nargs: 1, render: renderRealtime}),
		p.command(endpoint{use: "enable <project-id> <table>", short: "Send a table's changes to realtime subscribers (Postgres Changes)",
			example: "  arianet baas realtime enable 12 todos --old-records", method: http.MethodPut, path: "/projects/{0}/tables/{1}/realtime", nargs: 2, tableArgs: []int{1}, fixed: map[string]any{"enabled": true},
			body: []bodyFlag{{"old-records", "old_records", "bool", "include the old row in updates and deletes (REPLICA IDENTITY FULL)", false}},
			done: "Realtime is on for {1}."}),
		p.command(endpoint{use: "disable <project-id> <table>", short: "Stop sending a table's changes", example: "  arianet baas realtime disable 12 todos", method: http.MethodPut,
			path: "/projects/{0}/tables/{1}/realtime", nargs: 2, tableArgs: []int{1}, fixed: map[string]any{"enabled": false},
			done: "Realtime is off for {1}."}),
	)
}

// ─── cron ────────────────────────────────────────────────────────────────────

var baasCronCols = cols("ID", "id", "Name", "name", "Schedule", "schedule", "Kind", "kind", "Enabled", "enabled",
	"Next run", "next_run_at", "Last run", "last_run.status", "Last run at", "last_run.started_at")

var baasCronBody = []bodyFlag{
	{"name", "name", "string", "job name", false},
	{"schedule", "schedule", "string", `cron schedule, e.g. "*/5 * * * *" or "30 seconds"`, false},
	{"kind", "kind", "string", "sql or http (default: from --sql or --http-url)", false},
	{"sql", "sql", "string", "the SQL to run", false},
	{"http-url", "http.url", "string", "the URL to call", false},
	{"http-method", "http.method", "string", "GET, POST, PUT, PATCH or DELETE", false},
	{"http-header", "http.headers", "pairs", "a request header", false},
	{"http-body", "http.body", "string", "the request body", false},
	{"http-timeout-ms", "http.timeout_ms", "int", "the request timeout in milliseconds", false},
	{"enabled", "enabled", "bool", "the job runs on its schedule (default true)", false},
}

// cronKind fills kind from the flags given when it is missing.
func cronKind(_ []string, body map[string]any) (map[string]any, error) {
	if body["kind"] != nil {
		return body, nil
	}
	_, hasHTTP := body["http"].(map[string]any)
	switch {
	case body["sql"] != nil && hasHTTP:
		return nil, fmt.Errorf("a job runs SQL (--sql) or calls a URL (--http-url), not both")
	case body["sql"] != nil:
		body["kind"] = "sql"
	case hasHTTP:
		body["kind"] = "http"
	}
	return body, nil
}

func (p *product) baasCronCmd() *cobra.Command {
	currentJob := func(args []string) (map[string]any, error) {
		data, ok := p.fetchData("/projects/"+args[0]+"/cron/jobs", nil)
		if !ok {
			return nil, fmt.Errorf("could not read the jobs")
		}
		for _, j := range itemsOf(data) {
			if cell(j["id"]) == args[1] {
				return j, nil
			}
		}
		return nil, fmt.Errorf("project #%s has no Cron job #%s (arianet baas cron list)", args[0], args[1])
	}
	create := endpoint{use: "create <project-id>", short: "Create a Cron job that runs SQL or calls a URL", method: http.MethodPost,
		path: "/projects/{0}/cron/jobs", nargs: 1, rawBody: true, done: "Cron job created.", body: baasCronBody,
		example: `  arianet baas cron create 12 --name cleanup --schedule "0 3 * * *" --sql "delete from logs where at < now() - interval '30 days'"
  arianet baas cron create 12 --name ping --schedule "*/10 * * * *" --http-url https://example.com/hook --http-method POST`,
		prepare: func(args []string, body map[string]any) (map[string]any, error) {
			for _, f := range []string{"name", "schedule"} {
				if body[f] == nil {
					return nil, fmt.Errorf("--%s is required", f)
				}
			}
			return cronKind(args, body)
		}}
	return subgroup("cron", "Run SQL or call a URL on a schedule (Cron jobs)", []string{"crons"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the Cron jobs", example: "  arianet baas cron list 12", method: http.MethodGet,
			path: "/projects/{0}/cron/jobs", nargs: 1, cols: baasCronCols}),
		p.command(create),
		p.command(endpoint{use: "update <project-id> <job-id>", short: "Change a Cron job (the flags given; the rest stays)", method: http.MethodPut,
			path: "/projects/{0}/cron/jobs/{1}", nargs: 2, rawBody: true, done: "Cron job #{1} changed.", body: baasCronBody,
			example: `  arianet baas cron update 12 3 --schedule "0 4 * * *"`,
			prepare: func(args []string, body map[string]any) (map[string]any, error) {
				merged, err := updateFromCurrent(currentJob, "name", "schedule", "kind", "sql", "http", "enabled")(args, body)
				if err != nil {
					return nil, err
				}
				if body["sql"] != nil && body["kind"] == nil {
					merged["kind"] = "sql"
					delete(merged, "http")
				} else if _, ok := body["http"]; ok && body["kind"] == nil {
					merged["kind"] = "http"
					delete(merged, "sql")
				}
				return merged, nil
			}}),
		p.command(endpoint{use: "enable <project-id> <job-id>", short: "Turn a Cron job on", example: "  arianet baas cron enable 12 3", method: http.MethodPut,
			path: "/projects/{0}/cron/jobs/{1}/enabled", nargs: 2, fixed: map[string]any{"enabled": true}, done: "Cron job #{1} is on."}),
		p.command(endpoint{use: "disable <project-id> <job-id>", short: "Turn a Cron job off", example: "  arianet baas cron disable 12 3", method: http.MethodPut,
			path: "/projects/{0}/cron/jobs/{1}/enabled", nargs: 2, fixed: map[string]any{"enabled": false}, done: "Cron job #{1} is off."}),
		p.command(endpoint{use: "run <project-id> <job-id>", short: "Run a Cron job once, now", example: "  arianet baas cron run 12 3", method: http.MethodPost,
			path: "/projects/{0}/cron/jobs/{1}/run", nargs: 2, done: "Cron job #{1} started."}),
		p.command(endpoint{use: "runs <project-id> <job-id>", aliases: []string{"history"}, short: "Show a Cron job's runs (7 days)",
			example: "  arianet baas cron runs 12 3 --limit 20", method: http.MethodGet, path: "/projects/{0}/cron/jobs/{1}/runs", nargs: 2,
			query: []queryFlag{{"limit", "limit", "at most this many runs"}, {"before", "before", "the next page: runs before this ID"}},
			cols:  cols("ID", "id", "Status", "status", "Trigger", "trigger", "Started", "started_at", "Finished", "finished_at", "ms", "duration_ms", "Message", "message")}),
		p.command(endpoint{use: "delete <project-id> <job-id>", aliases: []string{"rm"}, short: "Delete a Cron job", example: "  arianet baas cron delete 12 3 --yes", method: http.MethodDelete,
			path: "/projects/{0}/cron/jobs/{1}", nargs: 2, confirm: "Delete Cron job #{1} of project #{0}?", done: "Cron job #{1} deleted."}),
		p.command(endpoint{use: "preview <project-id> <schedule>", short: "Check a schedule: its shortest interval and next five runs",
			method: http.MethodPost, path: "/projects/{0}/cron/preview", nargs: 2, done: "Schedule {1}:", prepare: argField(1, "schedule"),
			example: `  arianet baas cron preview 12 "*/15 * * * *"`}),
	)
}

// ─── queues ──────────────────────────────────────────────────────────────────

func (p *product) baasQueuesCmd() *cobra.Command {
	return subgroup("queues", "Message queues in the database", []string{"queue"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the queues", example: "  arianet baas queues list 12", method: http.MethodGet,
			path: "/projects/{0}/queues", nargs: 1,
			cols: cols("Name", "name", "Length", "length", "Total messages", "total_messages", "Oldest (s)", "oldest_age_seconds",
				"Newest (s)", "newest_age_seconds", "Created", "created_at")}),
		p.command(endpoint{use: "create <project-id> <name>", short: "Create a queue", example: "  arianet baas queues create 12 emails", method: http.MethodPost,
			path: "/projects/{0}/queues", nargs: 2, done: "Queue {1} created.", prepare: argField(1, "name")}),
		p.command(endpoint{use: "delete <project-id> <queue>", aliases: []string{"rm", "drop"}, short: "Delete a queue and its messages",
			example: "  arianet baas queues delete 12 emails --yes", method: http.MethodDelete, path: "/projects/{0}/queues/{1}", nargs: 2,
			confirm: "Delete queue {1} with all its messages?", done: "Queue {1} deleted."}),
		p.command(endpoint{use: "messages <project-id> <queue>", aliases: []string{"read"}, short: "Show a queue's messages (or its archive)",
			example: "  arianet baas queues messages 12 emails --limit 20\n  arianet baas queues messages 12 emails --archived", method: http.MethodGet, path: "/projects/{0}/queues/{1}/messages", nargs: 2,
			query:     []queryFlag{{"limit", "limit", "at most this many messages"}},
			boolQuery: []queryFlag{{"archived", "archived", "show the archive instead"}},
			cols: cols("ID", "msg_id", "Reads", "read_ct", "Enqueued", "enqueued_at", "Visible at", "vt", "Archived", "archived_at",
				"Message", "message")}),
		p.command(endpoint{use: "send <project-id> <queue>", short: "Send a message (a JSON value)", method: http.MethodPost,
			path: "/projects/{0}/queues/{1}/messages", nargs: 2, done: "Message sent to {1}.",
			example: `  arianet baas queues send 12 emails --message '{"to":"ana@example.com"}' --delay 60`,
			body: []bodyFlag{
				{"message", "message", "json", "the message as JSON", true},
				{"delay", "delay_seconds", "int", "seconds before it can be read", false},
			}}),
		p.command(endpoint{use: "delete-message <project-id> <queue> <message-id>", short: "Delete one message", example: "  arianet baas queues delete-message 12 emails 41 --yes", method: http.MethodDelete,
			path: "/projects/{0}/queues/{1}/messages/{2}", nargs: 3, confirm: "Delete message #{2} of queue {1}?", done: "Message #{2} deleted."}),
		p.command(endpoint{use: "purge <project-id> <queue>", short: "Delete every message of a queue (the archive stays)", example: "  arianet baas queues purge 12 emails --yes", method: http.MethodPost,
			path: "/projects/{0}/queues/{1}/purge", nargs: 2, confirm: "Delete every message of queue {1}?", done: "Queue {1} purged."}),
	)
}

// ─── database webhooks ───────────────────────────────────────────────────────

var baasWebhookCols = cols("ID", "id", "Name", "name", "Table", "table", "Events", "events", "URL", "url", "Enabled", "enabled",
	"Timeout (ms)", "timeout_ms", "Created", "created_at")

func baasWebhookBody(required bool) []bodyFlag {
	return []bodyFlag{
		{"name", "name", "string", "webhook name", required},
		{"table", "table", "string", "the table whose changes it sends", required},
		{"schema", "schema", "string", "the table's schema (default public)", false},
		{"event", "events", "strings", "INSERT, UPDATE and/or DELETE", required},
		{"url", "url", "string", "the https URL it POSTs to", required},
		{"header", "headers", "pairs", "a request header", false},
		{"timeout-ms", "timeout_ms", "int", "the request timeout in milliseconds", false},
		{"enabled", "enabled", "bool", "send events (default true)", false},
		{"dry-run", "dry_run", "bool", "only show the SQL it would run", false},
	}
}

func (p *product) baasWebhooksCmd() *cobra.Command {
	currentHook := func(args []string) (map[string]any, error) {
		data, ok := p.fetchData("/projects/"+args[0]+"/webhooks/"+url.PathEscape(args[1]), nil)
		obj, _ := data.(map[string]any)
		if !ok || obj == nil {
			return nil, fmt.Errorf("could not read webhook #%s", args[1])
		}
		return obj, nil
	}
	return subgroup("webhooks", "Database Webhooks: POST a table's inserts, updates and deletes to a URL", []string{"webhook"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the webhooks", example: "  arianet baas webhooks list 12", method: http.MethodGet,
			path: "/projects/{0}/webhooks", nargs: 1, cols: baasWebhookCols}),
		p.command(endpoint{use: "get <project-id> <webhook-id>", aliases: []string{"show"}, short: "Show one webhook", example: "  arianet baas webhooks get 12 4", method: http.MethodGet,
			path: "/projects/{0}/webhooks/{1}", nargs: 2}),
		p.command(endpoint{use: "create <project-id>", short: "Create a webhook; its signing secret is shown once", method: http.MethodPost,
			path: "/projects/{0}/webhooks", nargs: 1, done: "Webhook created. Its signing secret is shown only this once:",
			example: "  arianet baas webhooks create 12 --name orders --table orders --event INSERT,UPDATE --url https://example.com/hooks/orders",
			body:    baasWebhookBody(true)}),
		p.command(endpoint{use: "update <project-id> <webhook-id>", short: "Change a webhook (the flags given; the rest stays)", method: http.MethodPut,
			path: "/projects/{0}/webhooks/{1}", nargs: 2, done: "Webhook #{1} changed.", body: baasWebhookBody(false),
			example: "  arianet baas webhooks update 12 4 --enabled=false",
			prepare: updateFromCurrent(currentHook, "name", "schema", "table", "events", "url", "headers", "timeout_ms", "enabled")}),
		p.command(endpoint{use: "delete <project-id> <webhook-id>", aliases: []string{"rm"}, short: "Delete a webhook, its trigger and its queued events",
			example: "  arianet baas webhooks delete 12 4 --yes", method: http.MethodDelete, path: "/projects/{0}/webhooks/{1}", nargs: 2, confirm: "Delete webhook #{1} of project #{0}?", done: "Webhook #{1} deleted."}),
		p.command(endpoint{use: "deliveries <project-id> <webhook-id>", short: "Show a webhook's deliveries (7 days)", example: "  arianet baas webhooks deliveries 12 4 --status failed --limit 20", method: http.MethodGet,
			path: "/projects/{0}/webhooks/{1}/deliveries", nargs: 2,
			query: []queryFlag{{"status", "status", "only retrying, success or failed"}, {"limit", "limit", "at most this many"},
				{"before", "before", "the next page: deliveries before this ID"}},
			cols: cols("ID", "id", "Event", "event", "Status", "status", "Attempts", "attempts", "HTTP", "http_status", "ms", "duration_ms",
				"Error", "error", "Created", "created_at")}),
	)
}

// ─── vault ───────────────────────────────────────────────────────────────────

func (p *product) baasVaultCmd() *cobra.Command {
	secretBody := func(valueFile *string) func([]string, map[string]any) (map[string]any, error) {
		return func(_ []string, body map[string]any) (map[string]any, error) {
			if *valueFile == "" {
				return body, nil
			}
			if body["value"] != nil {
				return nil, fmt.Errorf("give --value or --value-file, not both")
			}
			b, err := readFileOrStdin(*valueFile)
			if err != nil {
				return nil, err
			}
			body["value"] = strings.TrimRight(string(b), "\r\n")
			return body, nil
		}
	}
	flags := []bodyFlag{
		{"name", "name", "string", "secret name", false},
		{"description", "description", "string", "what it is for", false},
		{"value", "value", "string", "the value (it stays in your shell history; prefer --value-file)", false},
	}
	var createFile, updateFile string
	create := p.command(endpoint{use: "create <project-id>", short: "Store a secret, encrypted with the project's own key", method: http.MethodPost,
		path: "/projects/{0}/vault/secrets", nargs: 1, done: "Secret stored.", body: flags, prepare: secretBody(&createFile),
		example: "  arianet baas vault create 12 --name stripe_key --value-file ./stripe.key\n  printf %s \"$KEY\" | arianet baas vault create 12 --name api_key --value-file -"})
	create.Flags().StringVar(&createFile, "value-file", "", "read the value from this file (- for standard input)")
	update := p.command(endpoint{use: "update <project-id> <secret-id>", short: "Change a secret's name, description or value", example: "  arianet baas vault update 12 9 --value-file ./payment.key\n  arianet baas vault update 12 9 --description 'live key'", method: http.MethodPut,
		path: "/projects/{0}/vault/secrets/{1}", nargs: 2, done: "Secret {1} changed.", body: flags, prepare: secretBody(&updateFile)})
	update.Flags().StringVar(&updateFile, "value-file", "", "read the value from this file (- for standard input)")
	return subgroup("vault", "Secrets stored encrypted with the project's own key, readable from your SQL", nil,
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the secrets (never their values)", example: "  arianet baas vault list 12", method: http.MethodGet,
			path: "/projects/{0}/vault/secrets", nargs: 1,
			cols: cols("ID", "id", "Name", "name", "Description", "description", "Created", "created_at", "Updated", "updated_at")}),
		create, update,
		p.command(endpoint{use: "reveal <project-id> <secret-id>", short: "Show a secret's value; recorded in your activity log", example: "  arianet baas vault reveal 12 9", method: http.MethodPost,
			path: "/projects/{0}/vault/secrets/{1}/reveal", nargs: 2, done: "Secret {1}:"}),
		p.command(endpoint{use: "delete <project-id> <secret-id>", aliases: []string{"rm"}, short: "Delete a secret", example: "  arianet baas vault delete 12 9 --yes", method: http.MethodDelete,
			path: "/projects/{0}/vault/secrets/{1}", nargs: 2, confirm: "Delete secret {1} of project #{0}?", done: "Secret {1} deleted."}),
	)
}
