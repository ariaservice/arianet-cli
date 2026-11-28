package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ariaservice/arianet-cli/internal/api"
)

// The console parity commands (arianet-infra-tasks#1373): every case runs
// one command against a fake BaaS API and checks the requests it sent.

const parityUpload = "0b9f2a7c-1d2e-4f50-8a6b-9c0d1e2f3a4b"

// parityRecorder answers like the BaaS API and records each request as
// "METHOD /path?query body" (the body as a Go map, or bytes=N).
type parityRecorder struct {
	mu   sync.Mutex
	got  []string
	size int64
}

func (rec *parityRecorder) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path := strings.TrimPrefix(r.URL.Path, "/baas/v1")
		line := r.Method + " " + path
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		if len(raw) > 0 {
			if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				var body any
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.UseNumber()
				if err := dec.Decode(&body); err != nil {
					t.Errorf("%s: body %q: %v", line, raw, err)
				}
				line += " " + fmt.Sprint(body)
			} else {
				line += fmt.Sprintf(" bytes=%d", len(raw))
			}
		}
		rec.mu.Lock()
		rec.got = append(rec.got, line)
		rec.mu.Unlock()

		answer := func(status int, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		switch {
		case r.Method == http.MethodGet && path == "/projects/12/cron/jobs":
			answer(200, `{"data":[{"id":3,"name":"cleanup","schedule":"0 3 * * *","kind":"sql","sql":"select 1","enabled":true,"next_run_at":null}]}`)
		case r.Method == http.MethodGet && path == "/projects/12/webhooks/4":
			answer(200, `{"data":{"id":4,"name":"orders","schema":"public","table":"orders","events":["INSERT"],"url":"https://example.com/h",
				"headers":{},"timeout_ms":5000,"enabled":true,"trigger_name":"t","stats":{}}}`)
		case r.Method == http.MethodGet && path == "/projects/12/auth/settings":
			answer(200, `{"data":{"site_url":"https://x.example","providers":{"google":{"enabled":false,"client_id":"old","scopes":""}},
				"hooks":{},"mfa":{"totp_enroll":true}},"meta":{"providers":["google","github"],"hook_kinds":["send_email"],"secrets_set":[]}}`)
		case r.Method == http.MethodGet && path == "/projects/12/auth/templates":
			answer(200, `{"data":[{"kind":"signup","custom":true,"subject":"Welcome","body":"<p>hello</p>"}]}`)
		case r.Method == http.MethodPut && strings.HasPrefix(path, "/projects/12/auth/secrets/hook:"):
			answer(200, `{"data":{"name":"hook:send_email","set":true,"value":"generated-signing-secret"}}`)
		case r.Method == http.MethodGet && strings.HasSuffix(path, "/download"), strings.HasSuffix(path, "/database/export"):
			w.Header().Set("Content-Type", "application/octet-stream")
			answer(200, "id,title\n1,milk\n")
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/uploads"):
			var b struct {
				Size int64 `json:"size"`
			}
			_ = json.Unmarshal(raw, &b)
			rec.size = b.Size
			answer(201, `{"data":{"id":"`+parityUpload+`","offset":0,"size":`+strconv.FormatInt(b.Size, 10)+`}}`)
		case r.Method == http.MethodPatch && strings.HasPrefix(path, "/projects/12/storage/uploads/"):
			off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
			next := off + int64(len(raw))
			answer(200, fmt.Sprintf(`{"data":{"id":%q,"offset":%d,"done":%v}}`, parityUpload, next, next == rec.size))
		case strings.HasSuffix(path, "/invoke"):
			answer(200, `{"data":{"status":200,"headers":{},"body":"hi there","body_base64":false,"truncated":false,"duration_ms":3}}`)
		case strings.HasSuffix(path, "/source"):
			answer(200, `{"data":{"version":2,"entrypoint":"hello/index.ts","files":[{"path":"hello/index.ts","content":"Deno.serve(() => new Response('hi'))"}],"binary_files":[]}}`)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet:
			answer(200, `{"data":[]}`)
		default:
			answer(200, `{"data":{"sql":["SELECT 1"]}}`)
		}
	}
}

func TestBaaSConsoleParityRequests(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	secret := file("secret.txt", "s3cret\n")
	csvFile := file("todos.csv", "title,done\nmilk,false\n")
	html := file("signup.html", "<p>hello</p>")
	big := file("big.bin", strings.Repeat("x", 3<<19)) // 1.5 MiB: two 1 MiB chunks
	out := filepath.Join(dir, "out.bin")

	cases := []struct {
		args []string
		want []string
	}{
		// projects
		{[]string{"projects", "move", "12", "--workspace", "3"}, []string{"PUT /projects/12/workspace map[workspace_id:3]"}},
		{[]string{"projects", "actions", "12", "--limit", "5"}, []string{"GET /projects/12/actions?limit=5"}},
		{[]string{"projects", "connect", "12"}, []string{"GET /projects/12/connect"}},
		{[]string{"projects", "pause-schedule", "12"}, []string{"GET /projects/12/settings/pause"}},
		// tables
		{[]string{"tables", "list", "12", "--schema", "app"}, []string{"GET /projects/12/tables?schema=app"}},
		{[]string{"tables", "get", "12", "todos"}, []string{"GET /projects/12/tables/public.todos"}},
		{[]string{"tables", "create", "12", "--name", "todos", "--column", "id:bigint:pk:identity", "--column", "title:text:notnull",
			"--column", "done:boolean:default=false"},
			[]string{"POST /projects/12/tables map[columns:[map[identity:by_default name:id primary_key:true type:bigint] map[name:title nullable:false type:text] map[default:false name:done type:boolean]] name:todos]"}},
		{[]string{"tables", "alter", "12", "todos", "--name", "tasks", "--rls=false"}, []string{"PATCH /projects/12/tables/public.todos map[name:tasks rls_enabled:false]"}},
		{[]string{"tables", "drop", "12", "todos", "--cascade", "--yes"}, []string{"DELETE /projects/12/tables/public.todos?cascade=true"}},
		{[]string{"tables", "columns", "add", "12", "todos", "--name", "owner", "--type", "uuid", "--ref-table", "profiles", "--ref-column", "id", "--on-delete", "cascade"},
			[]string{"POST /projects/12/tables/public.todos/columns map[name:owner references:map[column:id on_delete:cascade table:profiles] type:uuid]"}},
		{[]string{"tables", "columns", "alter", "12", "todos", "title", "--nullable=false"}, []string{"PATCH /projects/12/tables/public.todos/columns/title map[nullable:false]"}},
		{[]string{"tables", "columns", "drop", "12", "todos", "title", "--yes"}, []string{"DELETE /projects/12/tables/public.todos/columns/title"}},
		{[]string{"tables", "constraints", "add", "12", "todos", "--type", "unique", "--column", "owner,title"},
			[]string{"POST /projects/12/tables/public.todos/constraints map[columns:[owner title] type:unique]"}},
		{[]string{"tables", "constraints", "drop", "12", "todos", "todos_key", "--yes"}, []string{"DELETE /projects/12/tables/public.todos/constraints/todos_key"}},
		{[]string{"tables", "indexes", "list", "12", "app.todos"}, []string{"GET /projects/12/tables/app.todos/indexes"}},
		{[]string{"tables", "indexes", "create", "12", "todos", "--column", "owner,created_at", "--concurrently"},
			[]string{"POST /projects/12/tables/public.todos/indexes map[columns:[map[name:owner] map[name:created_at]] concurrently:true]"}},
		{[]string{"tables", "indexes", "drop", "12", "todos", "todos_owner_idx", "--concurrently", "--yes"},
			[]string{"DELETE /projects/12/tables/public.todos/indexes/todos_owner_idx?concurrently=true"}},
		{[]string{"tables", "rls", "enable", "12", "todos", "--force"}, []string{"PUT /projects/12/tables/public.todos/rls map[enabled:true force:true]"}},
		{[]string{"tables", "rls", "disable", "12", "todos", "--yes"}, []string{"PUT /projects/12/tables/public.todos/rls map[enabled:false]"}},
		{[]string{"tables", "policies", "create", "12", "todos", "--name", "own", "--role", "authenticated", "--using", "owner = auth.uid()"},
			[]string{"POST /projects/12/tables/public.todos/policies map[name:own roles:[authenticated] using:owner = auth.uid()]"}},
		{[]string{"tables", "policies", "drop", "12", "todos", "own", "--yes"}, []string{"DELETE /projects/12/tables/public.todos/policies/own"}},
		{[]string{"tables", "rows", "list", "12", "todos", "--limit", "2", "--order", "id.desc"}, []string{"GET /projects/12/tables/public.todos/rows?limit=2&order=id.desc"}},
		{[]string{"tables", "rows", "insert", "12", "todos", "--row", `{"title":"milk"}`}, []string{"POST /projects/12/tables/public.todos/rows map[rows:[map[title:milk]]]"}},
		{[]string{"tables", "rows", "update", "12", "todos", "--key", `{"id":1}`, "--set", `{"done":true}`},
			[]string{"PATCH /projects/12/tables/public.todos/rows map[key:map[id:1] values:map[done:true]]"}},
		{[]string{"tables", "rows", "delete", "12", "todos", "--key", `{"id":1}`, "--yes"}, []string{"DELETE /projects/12/tables/public.todos/rows map[keys:[map[id:1]]]"}},
		{[]string{"tables", "schemas", "12"}, []string{"GET /projects/12/schemas"}},
		{[]string{"tables", "column-types", "12"}, []string{"GET /projects/12/column-types"}},
		// database
		{[]string{"db", "settings", "12"}, []string{"GET /projects/12/database/settings"}},
		{[]string{"db", "ssl", "enforce", "12"}, []string{"PUT /projects/12/database/ssl map[enforced:true]"}},
		{[]string{"db", "ssl", "allow-plain", "12", "--yes"}, []string{"PUT /projects/12/database/ssl map[enforced:false]"}},
		{[]string{"db", "network", "12", "--allow", "203.0.113.0/24"}, []string{"PUT /projects/12/database/network map[allowed_cidrs:[203.0.113.0/24]]"}},
		{[]string{"db", "network", "12", "--any"}, []string{"PUT /projects/12/database/network map[allowed_cidrs:[]]"}},
		{[]string{"db", "password", "reset", "12", "--confirm", "ref"}, []string{"POST /projects/12/database/password/reset map[confirm:ref]"}},
		{[]string{"db", "schemas", "list", "12"}, []string{"GET /projects/12/database/schemas"}},
		{[]string{"db", "schemas", "create", "12", "app", "--grant-api-roles"}, []string{"POST /projects/12/database/schemas map[grant_api_roles:true name:app]"}},
		{[]string{"db", "schemas", "drop", "12", "app", "--cascade", "--yes"}, []string{"DELETE /projects/12/database/schemas/app?cascade=true"}},
		{[]string{"db", "extensions", "list", "12"}, []string{"GET /projects/12/database/extensions"}},
		{[]string{"db", "extensions", "enable", "12", "vector"}, []string{"POST /projects/12/database/extensions/vector/enable"}},
		{[]string{"db", "extensions", "disable", "12", "vector", "--yes"}, []string{"POST /projects/12/database/extensions/vector/disable"}},
		{[]string{"db", "enums", "list", "12", "--schema", "public"}, []string{"GET /projects/12/database/enums?schema=public"}},
		{[]string{"db", "enums", "create", "12", "status", "--value", "draft,published"}, []string{"POST /projects/12/database/enums map[name:status values:[draft published]]"}},
		{[]string{"db", "enums", "add-value", "12", "status", "archived", "--after", "published"},
			[]string{"POST /projects/12/database/enums/public.status/values map[after:published value:archived]"}},
		{[]string{"db", "enums", "rename-value", "12", "status", "draft", "drafted"}, []string{"PUT /projects/12/database/enums/public.status/values/draft map[name:drafted]"}},
		{[]string{"db", "enums", "drop", "12", "status", "--yes"}, []string{"DELETE /projects/12/database/enums/public.status"}},
		{[]string{"db", "functions", "list", "12"}, []string{"GET /projects/12/database/functions"}},
		{[]string{"db", "functions", "create", "12", "add", "--arg", "a:int", "--arg", "b:int", "--returns", "int", "--language", "sql", "--body", "select a + b"},
			[]string{"POST /projects/12/database/functions map[args:[map[name:a type:int] map[name:b type:int]] body:select a + b language:sql name:add returns:int]"}},
		{[]string{"db", "functions", "drop", "12", "16384", "--yes"}, []string{"DELETE /projects/12/database/functions/16384"}},
		{[]string{"db", "triggers", "list", "12"}, []string{"GET /projects/12/database/triggers"}},
		{[]string{"db", "triggers", "create", "12", "todos", "touch", "--timing", "BEFORE", "--event", "UPDATE", "--function", "touch_updated_at"},
			[]string{"POST /projects/12/database/triggers map[events:[UPDATE] function_name:touch_updated_at name:touch schema:public table:todos timing:BEFORE]"}},
		{[]string{"db", "triggers", "enable", "12", "todos", "touch"}, []string{"PUT /projects/12/database/triggers/public.todos/touch map[enabled:true]"}},
		{[]string{"db", "triggers", "disable", "12", "todos", "touch"}, []string{"PUT /projects/12/database/triggers/public.todos/touch map[enabled:false]"}},
		{[]string{"db", "triggers", "drop", "12", "todos", "touch", "--yes"}, []string{"DELETE /projects/12/database/triggers/public.todos/touch"}},
		{[]string{"db", "views", "list", "12"}, []string{"GET /projects/12/database/views"}},
		{[]string{"db", "views", "create", "12", "open_todos", "--query", "select 1"}, []string{"POST /projects/12/database/views map[name:open_todos query:select 1]"}},
		{[]string{"db", "views", "preview", "12", "select 1"}, []string{"POST /projects/12/database/views/preview map[query:select 1]"}},
		{[]string{"db", "views", "refresh", "12", "mv", "--concurrently"}, []string{"POST /projects/12/database/views/public.mv/refresh map[concurrently:true]"}},
		{[]string{"db", "views", "security", "12", "open_todos", "--invoker=true"}, []string{"PUT /projects/12/database/views/public.open_todos/security map[security_invoker:true]"}},
		{[]string{"db", "views", "drop", "12", "mv", "--materialized", "--yes"}, []string{"DELETE /projects/12/database/views/public.mv?materialized=true"}},
		{[]string{"db", "api-schemas", "get", "12"}, []string{"GET /projects/12/database/api-settings"}},
		{[]string{"db", "api-schemas", "set", "12", "--schema", "public,app"}, []string{"PUT /projects/12/database/api-settings map[exposed_schemas:[public app]]"}},
		{[]string{"db", "roles", "12"}, []string{"GET /projects/12/database/roles"}},
		{[]string{"db", "api-docs", "12"}, []string{"GET /projects/12/database/api-docs"}},
		{[]string{"db", "diagram", "12", "--schema", "public"}, []string{"GET /projects/12/database/diagram?schema=public"}},
		{[]string{"db", "export", "12", "--table", "todos", "--out", out}, []string{"GET /projects/12/database/export?table=public.todos"}},
		{[]string{"db", "export", "12", "--query", "select 1", "--out", out}, []string{"POST /projects/12/database/export map[query:select 1]"}},
		{[]string{"db", "import", "12", "todos", csvFile},
			[]string{"POST /projects/12/database/import map[columns:[title done] csv:title,done\nmilk,false\n header:true schema:public table:todos]"}},
		{[]string{"db", "import-limits", "12"}, []string{"GET /projects/12/database/import"}},
		// snippets
		{[]string{"snippets", "list", "12"}, []string{"GET /projects/12/sql/snippets"}},
		{[]string{"snippets", "create", "12", "--name", "q", "--query", "select 1"}, []string{"POST /projects/12/sql/snippets map[name:q query:select 1]"}},
		{[]string{"snippets", "update", "12", "5", "--name", "q2", "--query", "select 2"}, []string{"PUT /projects/12/sql/snippets/5 map[name:q2 query:select 2]"}},
		{[]string{"snippets", "delete", "12", "5", "--yes"}, []string{"DELETE /projects/12/sql/snippets/5"}},
		// realtime
		{[]string{"realtime", "info", "12"}, []string{"GET /projects/12/realtime"}},
		{[]string{"realtime", "enable", "12", "todos", "--old-records"}, []string{"PUT /projects/12/tables/public.todos/realtime map[enabled:true old_records:true]"}},
		{[]string{"realtime", "disable", "12", "todos"}, []string{"PUT /projects/12/tables/public.todos/realtime map[enabled:false]"}},
		// cron
		{[]string{"cron", "list", "12"}, []string{"GET /projects/12/cron/jobs"}},
		{[]string{"cron", "create", "12", "--name", "cleanup", "--schedule", "0 3 * * *", "--sql", "select 1"},
			[]string{"POST /projects/12/cron/jobs map[kind:sql name:cleanup schedule:0 3 * * * sql:select 1]"}},
		{[]string{"cron", "update", "12", "3", "--schedule", "0 4 * * *"},
			[]string{"GET /projects/12/cron/jobs", "PUT /projects/12/cron/jobs/3 map[enabled:true kind:sql name:cleanup schedule:0 4 * * * sql:select 1]"}},
		{[]string{"cron", "enable", "12", "3"}, []string{"PUT /projects/12/cron/jobs/3/enabled map[enabled:true]"}},
		{[]string{"cron", "disable", "12", "3"}, []string{"PUT /projects/12/cron/jobs/3/enabled map[enabled:false]"}},
		{[]string{"cron", "run", "12", "3"}, []string{"POST /projects/12/cron/jobs/3/run"}},
		{[]string{"cron", "runs", "12", "3", "--limit", "10"}, []string{"GET /projects/12/cron/jobs/3/runs?limit=10"}},
		{[]string{"cron", "delete", "12", "3", "--yes"}, []string{"DELETE /projects/12/cron/jobs/3"}},
		{[]string{"cron", "preview", "12", "*/15 * * * *"}, []string{"POST /projects/12/cron/preview map[schedule:*/15 * * * *]"}},
		// queues
		{[]string{"queues", "list", "12"}, []string{"GET /projects/12/queues"}},
		{[]string{"queues", "create", "12", "emails"}, []string{"POST /projects/12/queues map[name:emails]"}},
		{[]string{"queues", "delete", "12", "emails", "--yes"}, []string{"DELETE /projects/12/queues/emails"}},
		{[]string{"queues", "messages", "12", "emails", "--archived", "--limit", "5"}, []string{"GET /projects/12/queues/emails/messages?archived=true&limit=5"}},
		{[]string{"queues", "send", "12", "emails", "--message", `{"to":"a"}`, "--delay", "60"},
			[]string{"POST /projects/12/queues/emails/messages map[delay_seconds:60 message:map[to:a]]"}},
		{[]string{"queues", "delete-message", "12", "emails", "7", "--yes"}, []string{"DELETE /projects/12/queues/emails/messages/7"}},
		{[]string{"queues", "purge", "12", "emails", "--yes"}, []string{"POST /projects/12/queues/emails/purge"}},
		// webhooks
		{[]string{"webhooks", "list", "12"}, []string{"GET /projects/12/webhooks"}},
		{[]string{"webhooks", "get", "12", "4"}, []string{"GET /projects/12/webhooks/4"}},
		{[]string{"webhooks", "create", "12", "--name", "orders", "--table", "orders", "--event", "INSERT,UPDATE", "--url", "https://example.com/h"},
			[]string{"POST /projects/12/webhooks map[events:[INSERT UPDATE] name:orders table:orders url:https://example.com/h]"}},
		{[]string{"webhooks", "update", "12", "4", "--enabled=false"},
			[]string{"GET /projects/12/webhooks/4", "PUT /projects/12/webhooks/4 map[enabled:false events:[INSERT] headers:map[] name:orders schema:public table:orders timeout_ms:5000 url:https://example.com/h]"}},
		{[]string{"webhooks", "delete", "12", "4", "--yes"}, []string{"DELETE /projects/12/webhooks/4"}},
		{[]string{"webhooks", "deliveries", "12", "4", "--status", "failed"}, []string{"GET /projects/12/webhooks/4/deliveries?status=failed"}},
		// vault
		{[]string{"vault", "list", "12"}, []string{"GET /projects/12/vault/secrets"}},
		{[]string{"vault", "create", "12", "--name", "stripe", "--value-file", secret}, []string{"POST /projects/12/vault/secrets map[name:stripe value:s3cret]"}},
		{[]string{"vault", "update", "12", "abc", "--description", "new"}, []string{"PUT /projects/12/vault/secrets/abc map[description:new]"}},
		{[]string{"vault", "reveal", "12", "abc"}, []string{"POST /projects/12/vault/secrets/abc/reveal"}},
		{[]string{"vault", "delete", "12", "abc", "--yes"}, []string{"DELETE /projects/12/vault/secrets/abc"}},
		// backups and reports
		{[]string{"backups", "list", "12"}, []string{"GET /projects/12/backups"}},
		{[]string{"backups", "create", "12"}, []string{"POST /projects/12/backups"}},
		{[]string{"backups", "download", "12", "40", out}, []string{"GET /projects/12/backups/40/download"}},
		{[]string{"backups", "restore", "12", "40", "--confirm", "ref"}, []string{"POST /projects/12/backups/40/restore map[confirm:ref]"}},
		{[]string{"backups", "pitr", "12", "--to", "2026-11-28T09:30:00Z", "--confirm", "ref"},
			[]string{"POST /projects/12/backups/pitr map[confirm:ref target_time:2026-11-28T09:30:00Z]"}},
		{[]string{"reports", "12", "--range", "7d"}, []string{"GET /projects/12/reports?range=7d"}},
		// logs
		{[]string{"logs", "12", "--level", "error", "--method", "get"}, []string{"GET /projects/12/logs?level=error&method=GET"}},
		{[]string{"logs", "get", "12", "99"}, []string{"GET /projects/12/logs/99"}},
		{[]string{"logs", "queries", "list", "12"}, []string{"GET /projects/12/logs/queries"}},
		{[]string{"logs", "queries", "save", "12", "--name", "errs", "--filters", `{"status":"5"}`}, []string{"POST /projects/12/logs/queries map[filters:map[status:5] name:errs]"}},
		{[]string{"logs", "queries", "delete", "12", "2", "--yes"}, []string{"DELETE /projects/12/logs/queries/2"}},
		// storage
		{[]string{"storage", "buckets", "get", "12", "avatars"}, []string{"GET /projects/12/storage/buckets/avatars"}},
		{[]string{"storage", "buckets", "update", "12", "avatars", "--public=false"}, []string{"PUT /projects/12/storage/buckets/avatars map[public:false]"}},
		{[]string{"storage", "copy", "12", "avatars", "a/1.png", "b/1.png", "--upsert"}, []string{"POST /projects/12/storage/buckets/avatars/copy map[from:a/1.png to:b/1.png upsert:true]"}},
		{[]string{"storage", "move", "12", "avatars", "/a/1.png", "b/1.png", "--to-bucket", "archive"},
			[]string{"POST /projects/12/storage/buckets/avatars/move map[from:a/1.png to:b/1.png to_bucket:archive]"}},
		{[]string{"storage", "sign", "12", "avatars", "a/1.png", "--expires-in", "600"}, []string{"POST /projects/12/storage/buckets/avatars/sign map[expires_in:600 path:a/1.png]"}},
		{[]string{"storage", "upload-url", "12", "avatars", "a/1.png"}, []string{"POST /projects/12/storage/buckets/avatars/upload-url map[path:a/1.png]"}},
		{[]string{"storage", "uploads", "status", "12", parityUpload}, []string{"GET /projects/12/storage/uploads/" + parityUpload}},
		{[]string{"storage", "uploads", "cancel", "12", parityUpload, "--yes"}, []string{"DELETE /projects/12/storage/uploads/" + parityUpload}},
		{[]string{"storage", "upload", "12", "avatars", big, "--resumable", "--chunk-size", "1", "--content-type", "application/x-test"}, []string{
			"POST /projects/12/storage/buckets/avatars/uploads map[content_type:application/x-test path:big.bin size:1572864]",
			"PATCH /projects/12/storage/uploads/" + parityUpload + "?offset=0 bytes=1048576",
			"PATCH /projects/12/storage/uploads/" + parityUpload + "?offset=1048576 bytes=524288"}},
		{[]string{"storage", "ls", "12", "avatars", "--search", "me"}, []string{"GET /projects/12/storage/buckets/avatars/objects?search=me"}},
		{[]string{"storage", "policies", "list", "12"}, []string{"GET /projects/12/storage/policies"}},
		{[]string{"storage", "policies", "create", "12", "--template", "public_read", "--bucket", "avatars"},
			[]string{"POST /projects/12/storage/policies map[bucket:avatars template:public_read]"}},
		{[]string{"storage", "policies", "preview", "12", "--template", "custom", "--command", "SELECT", "--using", "true"},
			[]string{"POST /projects/12/storage/policies/preview map[policy:map[command:SELECT using:true] template:custom]"}},
		{[]string{"storage", "policies", "drop", "12", "objects", "public_read_avatars", "--yes"}, []string{"DELETE /projects/12/storage/policies/objects/public_read_avatars"}},
		{[]string{"storage", "s3-keys", "list", "12"}, []string{"GET /projects/12/storage/s3-keys"}},
		{[]string{"storage", "s3-keys", "create", "12", "--description", "ci"}, []string{"POST /projects/12/storage/s3-keys map[description:ci]"}},
		{[]string{"storage", "s3-keys", "revoke", "12", "AKIA1", "--yes"}, []string{"DELETE /projects/12/storage/s3-keys/AKIA1"}},
		// auth
		{[]string{"auth", "settings", "get", "12"}, []string{"GET /projects/12/auth/settings"}},
		{[]string{"auth", "settings", "set", "12", "--site-url", "https://shop.example.com", "--mfa-totp-enroll", "--rate-emails-per-hour", "30"},
			[]string{"PUT /projects/12/auth/settings map[mfa:map[totp_enroll:true] rate_limits:map[emails_per_hour:30] site_url:https://shop.example.com]"}},
		{[]string{"auth", "providers", "list", "12"}, []string{"GET /projects/12/auth/settings"}},
		{[]string{"auth", "providers", "set", "12", "google", "--enabled", "--client-id", "new", "--secret-file", secret}, []string{
			"PUT /projects/12/auth/secrets/provider:google map[value:s3cret]",
			"GET /projects/12/auth/settings",
			"PUT /projects/12/auth/settings map[providers:map[google:map[client_id:new enabled:true scopes:]]]"}},
		{[]string{"auth", "providers", "disable", "12", "google"},
			[]string{"GET /projects/12/auth/settings", "PUT /projects/12/auth/settings map[providers:map[google:map[client_id:old enabled:false scopes:]]]"}},
		{[]string{"auth", "hooks", "list", "12"}, []string{"GET /projects/12/auth/settings"}},
		{[]string{"auth", "hooks", "set", "12", "send_email", "--enabled", "--uri", "https://example.com/h", "--generate-secret"}, []string{
			"GET /projects/12/auth/settings",
			"PUT /projects/12/auth/secrets/hook:send_email map[generate:true]",
			"PUT /projects/12/auth/settings map[hooks:map[send_email:map[enabled:true uri:https://example.com/h]]]"}},
		{[]string{"auth", "hooks", "disable", "12", "send_email"},
			[]string{"GET /projects/12/auth/settings", "PUT /projects/12/auth/settings map[hooks:map[send_email:map[enabled:false]]]"}},
		{[]string{"auth", "secrets", "set", "12", "smtp", "--value-file", secret}, []string{"PUT /projects/12/auth/secrets/smtp map[value:s3cret]"}},
		{[]string{"auth", "secrets", "unset", "12", "smtp", "--yes"}, []string{"DELETE /projects/12/auth/secrets/smtp"}},
		{[]string{"auth", "smtp", "test", "12", "--to", "me@example.com"}, []string{"POST /projects/12/auth/smtp/test map[to:me@example.com]"}},
		{[]string{"auth", "templates", "list", "12"}, []string{"GET /projects/12/auth/templates"}},
		{[]string{"auth", "templates", "get", "12", "signup"}, []string{"GET /projects/12/auth/templates"}},
		{[]string{"auth", "templates", "set", "12", "signup", "--subject", "Hi", "--body-file", html},
			[]string{"PUT /projects/12/auth/templates/signup map[body:<p>hello</p> subject:Hi]"}},
		{[]string{"auth", "templates", "preview", "12", "signup", "--subject", "Hi", "--body", "<p>x</p>"},
			[]string{"POST /projects/12/auth/templates/signup/preview map[body:<p>x</p> subject:Hi]"}},
		{[]string{"auth", "templates", "reset", "12", "signup", "--yes"}, []string{"DELETE /projects/12/auth/templates/signup"}},
		{[]string{"auth", "audit", "12", "--action", "login", "--per-page", "5"}, []string{"GET /projects/12/auth/audit?action=login&per_page=5"}},
		{[]string{"auth", "sms", "12", "--phone", "09120000000"}, []string{"GET /projects/12/auth/sms?phone=09120000000"}},
		{[]string{"auth", "users", "update", "12", "u1", "--ban", "24h", "--app-metadata", `{"role":"editor"}`},
			[]string{"PUT /projects/12/auth/users/u1 map[app_metadata:map[role:editor] ban_duration:24h]"}},
		{[]string{"auth", "users", "send", "12", "u1", "--type", "recovery"}, []string{"POST /projects/12/auth/users/u1/send map[type:recovery]"}},
		{[]string{"auth", "users", "sessions", "list", "12", "u1"}, []string{"GET /projects/12/auth/users/u1/sessions"}},
		{[]string{"auth", "users", "sessions", "revoke", "12", "u1", "s1", "--yes"}, []string{"DELETE /projects/12/auth/users/u1/sessions/s1"}},
		{[]string{"auth", "users", "sessions", "revoke-all", "12", "u1", "--yes"}, []string{"DELETE /projects/12/auth/users/u1/sessions"}},
		{[]string{"auth", "users", "factors", "list", "12", "u1"}, []string{"GET /projects/12/auth/users/u1/factors"}},
		{[]string{"auth", "users", "factors", "delete", "12", "u1", "f1", "--yes"}, []string{"DELETE /projects/12/auth/users/u1/factors/f1"}},
		// functions
		{[]string{"functions", "update", "12", "hello", "--verify-jwt=false"}, []string{"PATCH /projects/12/functions/hello map[verify_jwt:false]"}},
		{[]string{"functions", "invoke", "12", "hello", "--body", `{"a":1}`, "--header", "X-A: 1"},
			[]string{`POST /projects/12/functions/hello/invoke map[body:{"a":1} headers:map[X-A:1]]`}},
		{[]string{"functions", "logs", "12", "hello", "--kind", "log"}, []string{"GET /projects/12/functions/hello/logs?kind=log"}},
		{[]string{"functions", "stats", "12", "hello", "--range", "7d"}, []string{"GET /projects/12/functions/hello/stats?range=7d"}},
		{[]string{"functions", "source", "12", "hello", "--version", "2"}, []string{"GET /projects/12/functions/hello/source?version=2"}},
		{[]string{"functions", "activate", "12", "hello", "2", "--yes"}, []string{"POST /projects/12/functions/hello/versions/2/activate"}},
		{[]string{"functions", "config", "get", "12"}, []string{"GET /projects/12/functions/config"}},
		{[]string{"functions", "config", "set", "12", "--expose-service-key=false"}, []string{"PUT /projects/12/functions/config map[expose_service_key:false]"}},
	}

	rec := &parityRecorder{}
	productTestServer(t, "table", api.BaaSPrefix, rec.handler(t))
	for _, c := range cases {
		rec.mu.Lock()
		rec.got = nil
		rec.mu.Unlock()
		runCaptured(t, newBaaSCmd(), c.args...)
		rec.mu.Lock()
		got := rec.got
		rec.mu.Unlock()
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s\n got: %q\nwant: %q", strings.Join(c.args, " "), got, c.want)
		}
	}
}

func TestBaaSConsoleParityOutput(t *testing.T) {
	rec := &parityRecorder{}
	productTestServer(t, "table", api.BaaSPrefix, rec.handler(t))

	out := runCaptured(t, newBaaSCmd(), "tables", "alter", "12", "todos", "--comment", "x")
	if !strings.Contains(out, "  SELECT 1") {
		t.Errorf("a DDL change prints its SQL:\n%s", out)
	}
	out = runCaptured(t, newBaaSCmd(), "functions", "invoke", "12", "hello")
	if !strings.Contains(out, "hi there") {
		t.Errorf("invoke prints the body:\n%s", out)
	}
	out = runCaptured(t, newBaaSCmd(), "functions", "source", "12", "hello", "--file", "hello/index.ts")
	if !strings.Contains(out, "Deno.serve") {
		t.Errorf("source --file prints the file:\n%s", out)
	}
	out = runCaptured(t, newBaaSCmd(), "auth", "templates", "get", "12", "signup")
	if !strings.Contains(out, "Subject: Welcome") || !strings.Contains(out, "<p>hello</p>") {
		t.Errorf("templates get:\n%s", out)
	}
	out = runCaptured(t, newBaaSCmd(), "auth", "providers", "list", "12")
	if !strings.Contains(out, "google") || !strings.Contains(out, "github") {
		t.Errorf("providers list shows the built-in providers:\n%s", out)
	}
	out = runCaptured(t, newBaaSCmd(), "auth", "hooks", "set", "12", "send_email", "--enabled", "--uri", "https://example.com/h", "--generate-secret")
	if !strings.Contains(out, "generated-signing-secret") || !strings.Contains(out, "only this once") {
		t.Errorf("a generated hook secret is shown once:\n%s", out)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "backup.dump")
	runCaptured(t, newBaaSCmd(), "backups", "download", "12", "40", file)
	if b, err := os.ReadFile(file); err != nil || string(b) != "id,title\n1,milk\n" {
		t.Errorf("backup download wrote %q, %v", b, err)
	}
}

func TestBaaSConsoleParityRefusals(t *testing.T) {
	productTestServer(t, "table", api.BaaSPrefix, func(w http.ResponseWriter, r *http.Request) { t.Errorf("nothing may be sent: %s", r.URL.Path) })
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"tables", "create", "12", "--name", "todos"}, "give the columns"},
		{[]string{"tables", "create", "12", "--name", "todos", "--column", "id"}, "expected name:type"},
		{[]string{"tables", "create", "12", "--name", "todos", "--column", "id:int:bogus"}, "unknown modifier"},
		{[]string{"tables", "rows", "update", "12", "todos", "--key", "{bad", "--set", "{}"}, "not valid JSON"},
		{[]string{"db", "network", "12"}, "--allow"},
		{[]string{"db", "network", "12", "--any", "--allow", "10.0.0.0/8"}, "--allow"},
		{[]string{"db", "export", "12"}, "--table or --query"},
		{[]string{"db", "functions", "create", "12", "f", "--returns", "int", "--language", "sql"}, "--body"},
		{[]string{"cron", "create", "12", "--name", "x"}, "--schedule is required"},
		{[]string{"cron", "create", "12", "--name", "x", "--schedule", "* * * * *", "--sql", "s", "--http-url", "https://x"}, "not both"},
		{[]string{"vault", "create", "12", "--name", "x", "--value", "a", "--value-file", "f"}, "not both"},
		{[]string{"auth", "secrets", "set", "12", "smtp"}, "--value-file"},
		{[]string{"auth", "templates", "set", "12", "signup", "--subject", "x"}, "--body-file"},
		{[]string{"backups", "download", "12", "x1"}, "invalid backup ID"},
		{[]string{"storage", "upload", "12", "b", "/dev/null", "--resumable", "--chunk-size", "65"}, "--chunk-size"},
	} {
		if err := baasRunErr(t, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", strings.Join(c.args, " "), err, c.want)
		}
	}
}
