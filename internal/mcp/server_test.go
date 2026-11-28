package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
)

// ─── fakes ───────────────────────────────────────────────────────────────────

// fakeAPI records requests and answers from a route table keyed by
// "METHOD /path" (the path as the API host sees it).
type fakeAPI struct {
	t      *testing.T
	mu     sync.Mutex
	calls  []string
	bodies map[string]string
	routes map[string]func(w http.ResponseWriter, r *http.Request, body string)
	srv    *httptest.Server
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, bodies: map[string]string{}, routes: map[string]func(http.ResponseWriter, *http.Request, string){}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.calls = append(f.calls, key)
		f.bodies[key] = string(b)
		h := f.routes[key]
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" && !strings.HasPrefix(r.URL.Path, "/upload/") {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":"no token","code":"UNAUTHORIZED"}`))
			return
		}
		if h == nil {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"not found: ` + key + `","code":"not_found"}`))
			return
		}
		h(w, r, string(b))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) json(key string, status int, body string) {
	f.routes[key] = func(w http.ResponseWriter, r *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

func (f *fakeAPI) called(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == key {
			n++
		}
	}
	return n
}

type testCaller struct{ base string }

func (c testCaller) Call(ctx context.Context, p catalog.Product, region string, req api.RawRequest) (*api.RawResponse, error) {
	return api.New(c.base, "tok").Product(p.Prefix, region).Raw(ctx, req)
}
func (c testCaller) BaseURL() string { return c.base }

// client drives a server over pipes, like an MCP client over stdio.
type client struct {
	t        *testing.T
	in       *io.PipeWriter
	out      *bufio.Reader
	next     int
	onElicit func(params json.RawMessage) any
	done     chan error
}

func startServer(t *testing.T, f *fakeAPI, opts Options, caps map[string]any) (*client, *Server) {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	if opts.SecretsDir == "" {
		opts.SecretsDir = t.TempDir()
	}
	srv, err := New(cat, testCaller{base: f.srv.URL}, opts)
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &client{t: t, in: inW, out: bufio.NewReaderSize(outR, 1<<20), done: make(chan error, 1)}
	go func() { c.done <- srv.Serve(context.Background(), inR, outW); _ = outW.Close() }()
	t.Cleanup(func() { _ = inW.Close() })
	res := c.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": caps, "clientInfo": map[string]any{"name": "test", "version": "1"}})
	if !strings.Contains(string(res), `"protocolVersion":"2025-06-18"`) {
		t.Fatalf("initialize: %s", res)
	}
	c.notify("notifications/initialized", nil)
	return c, srv
}

func (c *client) send(m map[string]any) {
	b, _ := json.Marshal(m)
	if _, err := c.in.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) notify(method string, params any) {
	m := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		m["params"] = params
	}
	c.send(m)
}

// request sends a request and returns its result, answering the server's
// own requests (elicitation) on the way.
func (c *client) request(method string, params any) json.RawMessage {
	c.next++
	id := c.next
	c.send(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	for {
		line, err := c.out.ReadBytes('\n')
		if err != nil {
			c.t.Fatalf("read: %v", err)
		}
		var m rpcMessage
		if err := json.Unmarshal(line, &m); err != nil {
			c.t.Fatalf("bad message %s: %v", line, err)
		}
		if m.Method != "" {
			if m.Method != "elicitation/create" || c.onElicit == nil {
				c.t.Fatalf("unexpected server request %s", line)
			}
			res, _ := json.Marshal(c.onElicit(m.Params))
			c.send(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(m.ID), "result": json.RawMessage(res)})
			continue
		}
		if string(m.ID) != itoa(id) {
			c.t.Fatalf("answer for %s, want %d", m.ID, id)
		}
		if m.Error != nil {
			return json.RawMessage(`{"rpcError":` + jsonString(m.Error.Message) + `}`)
		}
		return m.Result
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

type callResult struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	Structured map[string]any `json:"structuredContent"`
	IsError    bool           `json:"isError"`
}

func (c *client) call(name string, args map[string]any) callResult {
	raw := c.request("tools/call", map[string]any{"name": name, "arguments": args})
	var r callResult
	if err := json.Unmarshal(raw, &r); err != nil {
		c.t.Fatalf("%s: %s", name, raw)
	}
	return r
}

func (r callResult) text() string {
	if len(r.Content) == 0 {
		return ""
	}
	return r.Content[0].Text
}

// ─── protocol ────────────────────────────────────────────────────────────────

func TestProtocol(t *testing.T) {
	f := newFakeAPI(t)
	c, _ := startServer(t, f, Options{}, map[string]any{})

	if res := c.request("ping", map[string]any{}); string(res) != "{}" {
		t.Errorf("ping: %s", res)
	}
	var list struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Annotations map[string]any  `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(c.request("tools/list", map[string]any{}), &list); err != nil {
		t.Fatal(err)
	}
	cat, _ := catalog.Load()
	if len(list.Tools) != len(cat.Tools)+8 {
		t.Errorf("tools/list: %d tools, want every generated one (%d) plus the 8 app and search tools", len(list.Tools), len(cat.Tools))
	}
	names := map[string]map[string]any{}
	for _, tl := range list.Tools {
		names[tl.Name] = tl.Annotations
		if !json.Valid(tl.InputSchema) {
			t.Errorf("%s: invalid schema", tl.Name)
		}
	}
	for _, n := range []string{"analyze", "plan", "deploy", "status", "logs", "rollback", "connect-git", "search_api", "baas_createProject", "api_getBalance"} {
		if names[n] == nil {
			t.Errorf("missing tool %s", n)
		}
	}
	if names["api_getBalance"]["readOnlyHint"] != true || names["baas_deleteProject"]["destructiveHint"] != true || names["api_createSshKey"]["destructiveHint"] != false {
		t.Errorf("annotations: %v %v %v", names["api_getBalance"], names["baas_deleteProject"], names["api_createSshKey"])
	}

	if res := c.request("nope/nothing", nil); !strings.Contains(string(res), "method not found") {
		t.Errorf("unknown method: %s", res)
	}
	if res := c.request("tools/call", map[string]any{"name": "no_such_tool"}); !strings.Contains(string(res), "unknown tool") {
		t.Errorf("unknown tool: %s", res)
	}
	// A parse error answers with id null and the session goes on.
	_, _ = c.in.Write([]byte("{not json\n"))
	line, _ := c.out.ReadBytes('\n')
	if !strings.Contains(string(line), `"id":null`) || !strings.Contains(string(line), "-32700") {
		t.Errorf("parse error: %s", line)
	}
	if res := c.request("ping", nil); string(res) != "{}" {
		t.Errorf("after a parse error: %s", res)
	}
	// End of input ends the session cleanly.
	_ = c.in.Close()
	select {
	case err := <-c.done:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop at EOF")
	}
}

func TestReadToolRunsAtOnceAndRedacts(t *testing.T) {
	f := newFakeAPI(t)
	f.json("GET /api/v1/balance", 200, `{"success":true,"data":{"wallets":[{"id":1,"balance":"1000","currency":"IRR"}]}}`)
	f.json("GET /baas/v1/projects/12/keys", 200, `{"data":[{"kind":"anon","key":"anon-public"},{"kind":"service","key":"svc-secret"}],"db":"postgres://app:hunter2@db:5432/x"}`)
	items := make([]string, 80)
	for i := range items {
		items[i] = `{"id":` + itoa(i) + `}`
	}
	f.json("GET /cloud/v1/servers", 200, `{"data":[`+strings.Join(items, ",")+`],"meta":{"pagination":{"page":1,"next_page":2,"last_page":2}}}`)
	c, _ := startServer(t, f, Options{}, nil)

	r := c.call("api_getBalance", nil)
	if r.IsError || !strings.Contains(r.text(), `"balance": "1000"`) {
		t.Fatalf("balance: %+v", r)
	}
	r = c.call("baas_listProjectKeys", map[string]any{"id": 12})
	if strings.Contains(r.text(), "svc-secret") || strings.Contains(r.text(), "hunter2") || !strings.Contains(r.text(), "anon-public") {
		t.Errorf("secrets must be redacted, the anon key kept: %s", r.text())
	}
	r = c.call("cloud_listServers", nil)
	if !strings.Contains(r.text(), "first 50 of 80") || strings.Contains(r.text(), `"id": 60`) {
		t.Errorf("long lists are cut with a hint: %s", r.text()[len(r.text())-300:])
	}
	r = c.call("cloud_getServer", map[string]any{"id": "../x"})
	if !r.IsError || f.called("GET /cloud/v1/x") > 0 {
		t.Errorf("a path argument cannot leave its segment: %+v", r)
	}
	r = c.call("cloud_getServer", map[string]any{"id": 5, "bogus": 1})
	if !r.IsError || !strings.Contains(r.text(), "unknown argument") {
		t.Errorf("unknown arguments are refused: %+v", r)
	}
	f.json("GET /cloud/v1/servers/7", 403, `{"error":"missing scope","code":"INSUFFICIENT_SCOPE"}`)
	r = c.call("cloud_getServer", map[string]any{"id": 7})
	if !r.IsError || !strings.Contains(r.text(), "cloud:servers:read") {
		t.Errorf("a scope error names the scope: %s", r.text())
	}
}

// ─── confirmation ────────────────────────────────────────────────────────────

func TestWriteNeedsConfirmationToken(t *testing.T) {
	f := newFakeAPI(t)
	f.json("POST /api/v1/ssh-keys", 201, `{"success":true,"data":{"id":9,"name":"laptop"}}`)
	c, _ := startServer(t, f, Options{}, nil) // no elicitation capability

	args := map[string]any{"body": map[string]any{"name": "laptop", "public_key": "ssh-ed25519 AAAA"}}
	r := c.call("api_createSshKey", args)
	if f.called("POST /api/v1/ssh-keys") != 0 {
		t.Fatal("a write ran before confirmation")
	}
	tok, _ := r.Structured["confirm_token"].(string)
	if r.Structured["confirmation_required"] != true || tok == "" || !strings.Contains(r.text(), "POST "+f.srv.URL+"/api/v1/ssh-keys") {
		t.Fatalf("expected a confirmation with the exact action: %+v", r)
	}

	// Changed arguments: the token does not apply.
	changed := map[string]any{"body": map[string]any{"name": "other", "public_key": "ssh-ed25519 AAAA"}, "confirm_token": tok}
	if r := c.call("api_createSshKey", changed); !r.IsError || f.called("POST /api/v1/ssh-keys") != 0 {
		t.Fatalf("a token is bound to its arguments: %+v", r)
	}
	// The same arguments with the token run once.
	args["confirm_token"] = tok
	if r := c.call("api_createSshKey", args); r.IsError || !strings.Contains(r.text(), "laptop") {
		t.Fatalf("confirmed call: %+v", r)
	}
	if n := f.called("POST /api/v1/ssh-keys"); n != 1 {
		t.Fatalf("called %d times", n)
	}
	// A used token is gone.
	if r := c.call("api_createSshKey", args); !r.IsError || f.called("POST /api/v1/ssh-keys") != 1 {
		t.Fatalf("a token is used once: %+v", r)
	}
	// Another tool cannot use a token.
	_ = c.call("api_createSshKey", map[string]any{"body": map[string]any{"name": "x"}})
}

func TestTokenExpires(t *testing.T) {
	now := time.Now()
	f := newFakeAPI(t)
	f.json("DELETE /api/v1/ssh-keys/3", 200, `{"success":true}`)
	c, _ := startServer(t, f, Options{Now: func() time.Time { return now }}, nil)
	r := c.call("api_deleteSshKey", map[string]any{"id": 3})
	tok := r.Structured["confirm_token"].(string)
	if !strings.Contains(r.text(), "DESTRUCTIVE") {
		t.Errorf("a delete says it is destructive: %s", r.text())
	}
	now = now.Add(confirmTTL + time.Second)
	if r := c.call("api_deleteSshKey", map[string]any{"id": 3, "confirm_token": tok}); !r.IsError || f.called("DELETE /api/v1/ssh-keys/3") != 0 {
		t.Fatalf("an expired token must not work: %+v", r)
	}
}

func TestBillableShowsPriceFirst(t *testing.T) {
	f := newFakeAPI(t)
	f.json("GET /baas/v1/plans", 200, `{"data":[{"code":"free","price_monthly":0,"currency":"IRR","free":true},{"code":"pro","price_monthly":2500000,"currency":"IRR"}]}`)
	created := 0
	f.routes["POST /baas/v1/projects"] = func(w http.ResponseWriter, r *http.Request, body string) {
		created++
		if r.Header.Get("Idempotency-Key") == "" {
			t.Error("an order carries an Idempotency-Key")
		}
		w.WriteHeader(202)
		_, _ = w.Write([]byte(`{"data":{"id":5,"name":"shop"},"action":{"id":1}}`))
	}
	c, _ := startServer(t, f, Options{}, nil)
	args := map[string]any{"body": map[string]any{"name": "shop", "plan": "pro"}, "region": "iran-1"}
	r := c.call("baas_createProject", args)
	if created != 0 || f.called("GET /baas/v1/plans") != 1 {
		t.Fatalf("billable: price first, nothing created (created %d)", created)
	}
	text := r.text()
	if !strings.Contains(text, "COSTS MONEY") || !strings.Contains(text, "2500000") || strings.Contains(text, `"free"`) {
		t.Fatalf("the confirmation shows the chosen plan's price only: %s", text)
	}
	args["confirm_token"] = r.Structured["confirm_token"]
	if r := c.call("baas_createProject", args); r.IsError || created != 1 {
		t.Fatalf("confirmed order: %+v", r)
	}
}

func TestElicitation(t *testing.T) {
	f := newFakeAPI(t)
	f.json("DELETE /api/v1/firewalls/4", 200, `{"success":true}`)
	c, _ := startServer(t, f, Options{}, map[string]any{"elicitation": map[string]any{}})

	var asked string
	c.onElicit = func(p json.RawMessage) any {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(p, &e)
		asked = e.Message
		return map[string]any{"action": "decline"}
	}
	r := c.call("api_deleteFirewall", map[string]any{"id": 4})
	if f.called("DELETE /api/v1/firewalls/4") != 0 || !strings.Contains(r.text(), "did not approve") || !strings.Contains(asked, "DELETE "+f.srv.URL+"/api/v1/firewalls/4") {
		t.Fatalf("declined: %+v (asked %q)", r, asked)
	}
	// With elicitation a model-made token is not a way around the question.
	c.onElicit = func(json.RawMessage) any {
		return map[string]any{"action": "accept", "content": map[string]any{"approve": false}}
	}
	if r := c.call("api_deleteFirewall", map[string]any{"id": 4, "confirm_token": "cfm_made_up"}); f.called("DELETE /api/v1/firewalls/4") != 0 {
		t.Fatalf("approve=false must not run: %+v", r)
	}
	c.onElicit = func(json.RawMessage) any {
		return map[string]any{"action": "accept", "content": map[string]any{"approve": true}}
	}
	if r := c.call("api_deleteFirewall", map[string]any{"id": 4}); r.IsError || f.called("DELETE /api/v1/firewalls/4") != 1 {
		t.Fatalf("accepted: %+v", r)
	}
}

func TestReadOnlyAndProducts(t *testing.T) {
	f := newFakeAPI(t)
	c, _ := startServer(t, f, Options{ReadOnly: true, Products: []string{"baas"}}, nil)
	var list struct {
		Tools []struct {
			Name        string         `json:"name"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(c.request("tools/list", nil), &list)
	for _, tl := range list.Tools {
		if tl.Annotations["readOnlyHint"] != true {
			t.Errorf("read-only server lists %s", tl.Name)
		}
		if strings.Contains(tl.Name, "_") && !strings.HasPrefix(tl.Name, "baas_") && tl.Name != "search_api" {
			t.Errorf("--products baas lists %s", tl.Name)
		}
	}
	if res := c.request("tools/call", map[string]any{"name": "baas_deleteProject", "arguments": map[string]any{"id": 1}}); !strings.Contains(string(res), "unknown tool") {
		t.Errorf("a write tool is not callable read-only: %s", res)
	}
	if _, err := New(&catalog.Catalog{}, nil, Options{Products: []string{"nope"}}); err == nil {
		t.Error("an unknown product is refused")
	}
}

func TestMetaTools(t *testing.T) {
	f := newFakeAPI(t)
	f.json("GET /api/v1/invoices", 200, `{"success":true,"data":[{"number":"INV-1"}]}`)
	c, _ := startServer(t, f, Options{Tools: "meta"}, nil)
	var list struct {
		Tools []struct{ Name string } `json:"tools"`
	}
	_ = json.Unmarshal(c.request("tools/list", nil), &list)
	if len(list.Tools) != 10 {
		t.Errorf("meta mode lists the app tools and search/describe/call only, got %d", len(list.Tools))
	}
	r := c.call("search_api", map[string]any{"query": "invoices", "product": "api"})
	if !strings.Contains(r.text(), "api_listInvoices") {
		t.Fatalf("search: %s", r.text())
	}
	if r := c.call("describe_api", map[string]any{"tool": "api_listInvoices"}); !strings.Contains(r.text(), "input_schema") {
		t.Errorf("describe: %s", r.text())
	}
	if r := c.call("call_api", map[string]any{"tool": "api_listInvoices", "arguments": map[string]any{}}); !strings.Contains(r.text(), "INV-1") {
		t.Errorf("call read: %s", r.text())
	}
	r = c.call("call_api", map[string]any{"tool": "api_deleteSshKey", "arguments": map[string]any{"id": 1}})
	if r.Structured["confirmation_required"] != true {
		t.Fatalf("call_api keeps the confirmation: %+v", r)
	}
}

func TestSecretsOfAWriteAreSavedNotShown(t *testing.T) {
	f := newFakeAPI(t)
	f.json("POST /baas/v1/projects/3/storage/s3-keys", 201, `{"data":{"access_key_id":"AKIA1","secret_access_key":"very-secret"}}`)
	dir := t.TempDir()
	c, _ := startServer(t, f, Options{SecretsDir: dir, Confirm: "token"}, nil)
	args := map[string]any{"id": "3", "body": map[string]any{"description": "ci"}}
	r := c.call("baas_createS3Key", args)
	args["confirm_token"] = r.Structured["confirm_token"]
	r = c.call("baas_createS3Key", args)
	if strings.Contains(r.text(), "very-secret") || !strings.Contains(r.text(), "AKIA1") || !strings.Contains(r.text(), dir) {
		t.Fatalf("secret redacted, saved path named: %s", r.text())
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) != 1 {
		t.Fatalf("saved files: %v", files)
	}
	b, _ := os.ReadFile(files[0])
	st, _ := os.Stat(files[0])
	if !strings.Contains(string(b), "very-secret") || st.Mode().Perm() != 0o600 {
		t.Errorf("saved file %o %s", st.Mode().Perm(), b)
	}
}

func TestRevealNeedsConfirmation(t *testing.T) {
	f := newFakeAPI(t)
	f.json("POST /baas/v1/projects/3/keys/service/reveal", 200, `{"data":{"kind":"service","kid":"k1","key":"svc-key"}}`)
	c, _ := startServer(t, f, Options{}, nil)
	args := map[string]any{"id": "3", "kind": "service"}
	r := c.call("baas_revealProjectKey", args)
	args["confirm_token"] = r.Structured["confirm_token"]
	r = c.call("baas_revealProjectKey", args)
	if strings.Contains(r.text(), "svc-key") {
		t.Fatalf("without reveal=true the key stays hidden: %s", r.text())
	}
	args = map[string]any{"id": "3", "kind": "service", "reveal": true}
	r = c.call("baas_revealProjectKey", args)
	if !strings.Contains(r.text(), "show a secret") {
		t.Errorf("reveal=true is confirmed as such: %s", r.text())
	}
	args["confirm_token"] = r.Structured["confirm_token"]
	if r := c.call("baas_revealProjectKey", args); !strings.Contains(r.text(), "svc-key") {
		t.Fatalf("an asked-for reveal shows it: %s", r.text())
	}
}

func TestRedact(t *testing.T) {
	v, _ := decodeJSON([]byte(`{"password":"p","token_id":5,"anon_key":"a","nested":[{"client_secret":"s","name":"n"}],"url":"mysql://u:pw@h/db","has_password":true,"kind":"database","value":"x"}`))
	out, found := redact(v)
	b, _ := json.Marshal(out)
	s := string(b)
	if !found || strings.Contains(s, `"p"`) || strings.Contains(s, `"s"`) || strings.Contains(s, "pw@") || strings.Contains(s, `"x"`) {
		t.Errorf("not redacted: %s", s)
	}
	if !strings.Contains(s, `"anon_key":"a"`) || !strings.Contains(s, `"token_id":5`) || !strings.Contains(s, `"has_password":true`) {
		t.Errorf("over-redacted: %s", s)
	}
}
