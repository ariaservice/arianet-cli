package tasks

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// route answers one "METHOD /prefix/path" of the fake API.
type route struct {
	status int
	body   string
}

type fakeAPI struct {
	mu     sync.Mutex
	routes map[string]route
	calls  []string
	bodies map[string]string
	keys   map[string]string // call -> Idempotency-Key
	query  map[string]string // call -> its last query string
}

func newAPI() *fakeAPI {
	return &fakeAPI{routes: map[string]route{}, bodies: map[string]string{}, keys: map[string]string{}, query: map[string]string{}}
}

func (f *fakeAPI) on(call string, status int, body string) { f.routes[call] = route{status, body} }

func (f *fakeAPI) Call(_ context.Context, p catalog.Product, _ string, r engine.Request) (*engine.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + p.Prefix + r.Path
	f.calls = append(f.calls, call)
	f.query[call] = r.Query.Encode()
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		f.bodies[call] = string(b)
	}
	if k := r.Headers["Idempotency-Key"]; k != "" {
		f.keys[call] = k
	}
	rt, ok := f.routes[call]
	if !ok {
		return nil, &engine.APIError{Status: 404, Code: "NOT_FOUND", Message: "not found: " + call}
	}
	if rt.status >= 300 {
		var e struct {
			Code    string `json:"code"`
			Message string `json:"error"`
		}
		_ = json.Unmarshal([]byte(rt.body), &e)
		return nil, &engine.APIError{Status: rt.status, Code: e.Code, Message: e.Message, Body: json.RawMessage(rt.body)}
	}
	return &engine.Response{Status: rt.status, ContentType: "application/json", Body: []byte(rt.body)}, nil
}

func (f *fakeAPI) BaseURL() string { return "https://api.example.test" }

func (f *fakeAPI) lastQuery(call string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.query[call]
}

func (f *fakeAPI) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

// fakePanel is an approvals service in memory.
type fakePanel struct {
	mu       sync.Mutex
	requests []engine.PanelRequest
	state    map[string]*engine.PanelApproval
	hash     map[string]string
	refuse   *engine.PanelRefusal
	// noPurchases refuses a billable request, as the remote server does
	// for a connection that may not buy.
	noPurchases bool
}

func (p *fakePanel) Request(_ context.Context, r engine.PanelRequest) (*engine.PanelApproval, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refuse != nil {
		return nil, p.refuse
	}
	if p.noPurchases && r.Billable {
		return nil, &engine.PanelRefusal{Code: "purchases_not_allowed", Message: "no"}
	}
	p.requests = append(p.requests, r)
	id := fmt.Sprintf("apr_%026d", len(p.requests))
	a := &engine.PanelApproval{ID: id, Status: engine.ApprovalPending, URL: "https://panel.example.test/users/ai-connections/approvals/" + id, Amount: r.Amount, ExpiresAt: time.Now().Add(30 * time.Minute)}
	p.state[id], p.hash[id] = a, r.Tool+"|"+r.ArgsHash
	return a, nil
}

func (p *fakePanel) Status(_ context.Context, id string) (*engine.PanelApproval, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.state[id]
	if !ok {
		return nil, &engine.PanelRefusal{Code: "not_found"}
	}
	c := *a
	return &c, nil
}

func (p *fakePanel) Consume(_ context.Context, id, tool, hash string) (*engine.PanelApproval, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.state[id]
	if !ok {
		return nil, &engine.PanelRefusal{Code: "not_found"}
	}
	if p.hash[id] != tool+"|"+hash {
		return nil, &engine.PanelRefusal{Code: "mismatch", Status: a.Status}
	}
	if a.Status != engine.ApprovalApproved {
		return nil, &engine.PanelRefusal{Code: "not_approved", Status: a.Status}
	}
	a.Status = engine.ApprovalConsumed
	c := *a
	return &c, nil
}

func (p *fakePanel) set(id, status string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state[id].Status = status
}

// remoteTiers is the remote server's rule: paid -> panel, destructive ->
// confirm, the rest runs.
func remoteTiers(t *engine.Tool) engine.Tier {
	switch t.Class {
	case catalog.ClassBillable:
		return engine.TierPanel
	case catalog.ClassDestructive:
		return engine.TierConfirm
	}
	return engine.TierRun
}

func setup(t *testing.T) (*engine.Engine, *fakeAPI, *fakePanel) {
	t.Helper()
	pollEvery = time.Millisecond
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	api := newAPI()
	panel := &fakePanel{state: map[string]*engine.PanelApproval{}, hash: map[string]string{}}
	e, err := engine.New(cat, api, engine.Options{Tools: "meta", Confirm: "token", Extra: Tools, Tiers: remoteTiers, Panel: panel, ExplicitAnnotations: true})
	if err != nil {
		t.Fatal(err)
	}
	return e, api, panel
}

func call(t *testing.T, e *engine.Engine, name string, args map[string]any) *engine.ToolResult {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"name": name, "arguments": args})
	res, rerr := e.CallTool(context.Background(), raw)
	if rerr != nil {
		t.Fatalf("%s: %v", name, rerr.Message)
	}
	return res
}

func text(r *engine.ToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(fmt.Sprint(c["text"]))
	}
	return b.String()
}

func structured(t *testing.T, r *engine.ToolResult) map[string]any {
	t.Helper()
	b, _ := json.Marshal(r.StructuredContent)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}

func TestToolsListedWithAnnotationsAndApprovalID(t *testing.T) {
	e, _, _ := setup(t)
	raw, _ := json.Marshal(e.ListTools())
	var l struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Annotations map[string]any  `json:"annotations"`
		} `json:"tools"`
	}
	_ = json.Unmarshal(raw, &l)
	seen := map[string]bool{}
	for _, tl := range l.Tools {
		seen[tl.Name] = true
		if len(tl.Annotations) != 4 {
			t.Errorf("%s: annotations %v", tl.Name, tl.Annotations)
		}
		hasApproval := strings.Contains(string(tl.InputSchema), `"approval_id"`)
		if (tl.Name == "create_baas_project" || tl.Name == "create_server" || tl.Name == "call_api" || tl.Name == "run_command") != hasApproval {
			t.Errorf("%s: approval_id in schema = %v", tl.Name, hasApproval)
		}
		if tl.Name == "rollback_site" && tl.Annotations["destructiveHint"] != true {
			t.Errorf("rollback_site must be destructive")
		}
		switch tl.Name {
		case "get_project_brief", "read_code", "list_versions", "get_version_diff", "export_code":
			if tl.Annotations["readOnlyHint"] != true {
				t.Errorf("%s must be read-only", tl.Name)
			}
		case "rollback_version":
			if tl.Annotations["destructiveHint"] != true || tl.Annotations["readOnlyHint"] == true {
				t.Errorf("rollback_version must be destructive")
			}
		}
	}
	for _, n := range []string{"get_project_brief", "create_baas_project", "run_baas_migrations", "deploy_site", "create_repository", "write_files", "read_code", "list_versions", "get_version_diff", "rollback_version", "export_code", "deploy_status", "get_logs", "rollback_site", "create_server", "server_power", "run_command", "server_agent_status"} {
		if !seen[n] {
			t.Errorf("%s not served", n)
		}
	}
}

func TestCreateBaaSProjectNeedsPanelApprovalAndRunsItOnce(t *testing.T) {
	e, api, panel := setup(t)
	api.on("GET /baas/v1/plans", 200, `{"data":[{"code":"free","name":"Free","name_fa":"رایگان","free":true,"price_monthly":0,"currency":"IRR"},{"code":"pro","name":"Pro","free":false,"price_monthly":2500000,"currency":"IRR"}]}`)
	api.on("POST /baas/v1/projects", 202, `{"data":{"id":"41","name":"shop","state":"provisioning"},"action":{"id":9}}`)
	api.on("GET /baas/v1/projects/41", 200, `{"data":{"id":"41","name":"shop","state":"active","endpoint":"https://abc.baas.example.test","region":"iran-1","running_action":null}}`)
	api.on("POST /baas/v1/projects/41/keys/anon/reveal", 200, `{"data":{"kind":"anon","kid":"k1","key":"eyJanon"}}`)

	args := map[string]any{"name": "shop", "plan": "pro"}
	first := call(t, e, "create_baas_project", args)
	sc := structured(t, first)
	if sc["approval_required"] != true || api.called("POST /baas/v1/projects") {
		t.Fatalf("expected an approval and no order: %s", text(first))
	}
	if len(panel.requests) != 1 || *panel.requests[0].Amount != 250000 || !strings.Contains(panel.requests[0].Summary, "shop") {
		t.Fatalf("panel request %+v", panel.requests)
	}
	apr := sc["approval_id"].(string)
	if !strings.Contains(text(first), "https://panel.example.test/users/ai-connections/approvals/"+apr) {
		t.Fatalf("no link: %s", text(first))
	}

	// Still pending: nothing runs (the wait is cut short by the context).
	withApproval := map[string]any{"name": "shop", "plan": "pro", "approval_id": apr}
	// Other arguments with the same approval are refused.
	other := call(t, e, "create_baas_project", map[string]any{"name": "shop2", "plan": "pro", "approval_id": apr})
	if !other.IsError || api.called("POST /baas/v1/projects") {
		t.Fatalf("other arguments ran: %s", text(other))
	}

	panel.set(apr, engine.ApprovalApproved)
	done := call(t, e, "create_baas_project", withApproval)
	if done.IsError {
		t.Fatalf("create failed: %s", text(done))
	}
	out := structured(t, done)
	if out["anon_key"] != "eyJanon" || out["endpoint"] != "https://abc.baas.example.test" || out["ready"] != true {
		t.Fatalf("answer %v", out)
	}
	if api.keys["POST /baas/v1/projects"] != engine.IdempotencyKey("approval:"+apr) {
		t.Fatalf("idempotency key %q", api.keys["POST /baas/v1/projects"])
	}
	if strings.Contains(text(done), "service") && strings.Contains(text(done), "eyJservice") {
		t.Fatal("service key leaked")
	}
	again := call(t, e, "create_baas_project", withApproval)
	if !again.IsError || !strings.Contains(text(again), "used already") {
		t.Fatalf("an approval ran twice: %s", text(again))
	}
}

func TestCreateBaaSProjectPaidPlanRefusedWithoutPurchases(t *testing.T) {
	e, api, panel := setup(t)
	api.on("GET /baas/v1/plans", 200, `{"data":[{"code":"free","free":true,"price_monthly":0,"currency":"IRR"},{"code":"pro","free":false,"price_monthly":2500000,"currency":"IRR"}]}`)
	panel.noPurchases = true
	res := call(t, e, "create_baas_project", map[string]any{"name": "shop", "plan": "pro"})
	if !res.IsError || !strings.Contains(text(res), "may not order or pay") || len(panel.requests) != 0 {
		t.Fatalf("got %s", text(res))
	}
	if api.called("POST /baas/v1/projects") {
		t.Fatal("a paid project was ordered without purchase permission")
	}
}

// A free plan costs nothing: it needs no purchase permission, only the
// panel approval of an irreversible free action (arianet-infra-tasks#1448).
func TestCreateBaaSProjectFreePlanNeedsNoPurchasePermission(t *testing.T) {
	for _, plan := range []string{"free", ""} {
		e, api, panel := setup(t)
		api.on("GET /baas/v1/plans", 200, `{"data":[{"code":"free","free":true,"price_monthly":0,"currency":"IRR"},{"code":"pro","free":false,"price_monthly":2500000,"currency":"IRR"}]}`)
		panel.noPurchases = true
		args := map[string]any{"name": "shop"}
		if plan != "" {
			args["plan"] = plan
		}
		res := call(t, e, "create_baas_project", args)
		if res.IsError || structured(t, res)["approval_required"] != true {
			t.Fatalf("plan %q: expected a panel approval, got %s", plan, text(res))
		}
		if len(panel.requests) != 1 || panel.requests[0].Billable || panel.requests[0].Amount == nil || *panel.requests[0].Amount != 0 {
			t.Fatalf("plan %q: panel request %+v", plan, panel.requests)
		}
		if api.called("POST /baas/v1/projects") {
			t.Fatalf("plan %q: ordered before approval", plan)
		}
	}
}

func TestPaidPlanIsFiledAsAPurchase(t *testing.T) {
	e, api, panel := setup(t)
	api.on("GET /baas/v1/plans", 200, `{"data":[{"code":"pro","free":false,"price_monthly":2500000,"currency":"IRR"}]}`)
	call(t, e, "create_baas_project", map[string]any{"name": "shop", "plan": "pro"})
	if len(panel.requests) != 1 || !panel.requests[0].Billable || *panel.requests[0].Amount != 250000 {
		t.Fatalf("panel request %+v", panel.requests)
	}
}

func TestRunMigrationsDryRunByDefaultAndConfirmsForReal(t *testing.T) {
	e, api, _ := setup(t)
	api.on("POST /baas/v1/projects/7/migrations", 200, `{"data":{"applied":["001_init.sql"]}}`)
	migs := []any{map[string]any{"name": "001_init.sql", "sql": "create table t(id int);"}}

	dry := call(t, e, "run_baas_migrations", map[string]any{"project": "7", "migrations": migs})
	if dry.IsError || !strings.Contains(api.bodies["POST /baas/v1/projects/7/migrations"], `"dry_run":true`) {
		t.Fatalf("dry run: %s / %s", text(dry), api.bodies["POST /baas/v1/projects/7/migrations"])
	}

	api.calls = nil
	args := map[string]any{"project": "7", "migrations": migs, "dry_run": false}
	first := call(t, e, "run_baas_migrations", args)
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || api.called("POST /baas/v1/projects/7/migrations") {
		t.Fatalf("expected a confirmation: %s", text(first))
	}
	args["confirm_token"] = tok
	done := call(t, e, "run_baas_migrations", args)
	if done.IsError || !strings.Contains(api.bodies["POST /baas/v1/projects/7/migrations"], `"dry_run":false`) {
		t.Fatalf("real run: %s", text(done))
	}
}

func TestDeploySiteFromFilesUploadsAndFinalizes(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	}))
	defer srv.Close()
	allowPlainHTTP = true
	defer func() { allowPlainHTTP = false }()

	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/sites", 200, `{"data":[]}`)
	api.on("GET /baas/v1/projects/7", 200, `{"data":{"id":"7","name":"My Shop"}}`)
	api.on("POST /baas/v1/projects/7/sites", 201, `{"data":{"name":"my-shop"}}`)
	api.on("POST /baas/v1/projects/7/sites/my-shop/deployments", 201, `{"data":{"deployment":{"id":5},"upload":{"url":"`+srv.URL+`/up","method":"PUT","max_bytes":1000000,"max_files":100}}}`)
	api.on("POST /baas/v1/projects/7/sites/my-shop/deployments/5/finalize", 200, `{"data":{"id":5,"status":"ready","live":true}}`)

	res := call(t, e, "deploy_site", map[string]any{"project": "7", "files": map[string]any{
		"index.html":    "<h1>hi</h1>",
		"assets/app.js": "console.log(1)",
		"img/logo.png":  map[string]any{"base64": "iVBORw0KGgo="},
	}})
	if res.IsError {
		t.Fatalf("deploy failed: %s", text(res))
	}
	gz, err := gzip.NewReader(bytes.NewReader(got))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "assets/app.js,img/logo.png,index.html" {
		t.Fatalf("archive %v", names)
	}

	bad := call(t, e, "deploy_site", map[string]any{"project": "7", "files": map[string]any{"../etc/passwd": "x", "index.html": "y"}})
	if !bad.IsError {
		t.Fatal("a path outside the site was accepted")
	}
}

func TestDeploySiteFromGitAsksToLinkTheAccount(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/git", 200, `{"data":null}`)
	api.on("GET /baas/v1/projects/7/git/providers", 200, `{"providers":[{"provider":"github","oauth":true,"install_url":"https://github.com/apps/arianet/installations/new"}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[]}`)
	res := call(t, e, "deploy_site", map[string]any{"project": "7", "git": map[string]any{"repo": "octo/shop", "branch": "main"}})
	if res.IsError || !strings.Contains(text(res), "/baas/projects/7/git?link=github") || strings.Contains(text(res), "New repository") {
		t.Fatalf("got %s", text(res))
	}
	// The region's own one-click link wins (#1507).
	api.on("GET /baas/v1/projects/7/git/providers", 200, `{"providers":[{"provider":"github","oauth":true,"link_url":"https://panel.example/baas/projects/7/git?link=github"}]}`)
	res = call(t, e, "deploy_site", map[string]any{"project": "7", "git": map[string]any{"repo": "octo/shop", "branch": "main"}})
	if !strings.Contains(text(res), "https://panel.example/baas/projects/7/git?link=github") {
		t.Fatalf("got %s", text(res))
	}

	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[{"id":17,"provider":"github","status":"active"}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts/17/detect", 200, `{"framework":"vite","package_manager":"npm","build_command":"npm run build","output_dir":"dist","site_name":"shop"}`)
	api.on("PUT /baas/v1/projects/7/git", 201, `{"data":{"repo":"octo/shop"}}`)
	api.on("POST /baas/v1/projects/7/git/deployments", 202, `{"data":{"id":88,"status":"queued"}}`)
	res = call(t, e, "deploy_site", map[string]any{"project": "7", "git": map[string]any{"repo": "https://github.com/octo/shop.git", "branch": "main"}})
	if res.IsError {
		t.Fatalf("connect failed: %s", text(res))
	}
	body := api.bodies["PUT /baas/v1/projects/7/git"]
	for _, want := range []string{`"git_account_id":17`, `"repo":"octo/shop"`, `"production_branch":"main"`, `"output_dir":"dist"`, `"name":"shop"`} {
		if !strings.Contains(body, want) {
			t.Errorf("connect body %s lacks %s", body, want)
		}
	}
}

func TestRollbackPicksThePreviousReadyDeployment(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/sites", 200, `{"data":[{"name":"web"}]}`)
	api.on("GET /baas/v1/projects/7/sites/web/deployments", 200, `{"data":[{"id":9,"status":"ready","live":true},{"id":8,"status":"failed"},{"id":7,"status":"ready"}]}`)
	api.on("POST /baas/v1/projects/7/sites/web/deployments/7/promote", 200, `{"data":{"id":7,"live":true}}`)
	args := map[string]any{"project": "7"}
	first := call(t, e, "rollback_site", args)
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || !strings.Contains(text(first), "deployments/7/promote") {
		t.Fatalf("expected a confirmation for deployment 7: %s", text(first))
	}
	done := call(t, e, "rollback_site", map[string]any{"project": "7", "confirm_token": tok})
	if done.IsError || !api.called("POST /baas/v1/projects/7/sites/web/deployments/7/promote") {
		t.Fatalf("rollback: %s", text(done))
	}
}

func TestProjectBriefHasTheBuildModelAndNoSecrets(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7", 200, `{"data":{"id":"7","name":"shop","ref":"abc","region":"iran-1","plan":"free","state":"active","endpoint":"https://abc.baas.example.test"}}`)
	api.on("GET /baas/v1/projects/7/git", 200, `{"data":{"provider":"github","repo":"octo/shop","production_branch":"main","site":{"name":"shop"},"token_hint":"ghp_…"}}`)
	api.on("GET /baas/v1/projects/7/auth/settings", 200, `{"data":{"email_enabled":true,"external_github_enabled":true,"jwt_secret":"s3cret","site_url":"https://shop.example.test"}}`)
	api.on("GET /baas/v1/projects/7/storage/buckets", 200, `{"data":[{"name":"avatars","public":true}]}`)
	api.on("GET /baas/v1/projects/7/functions", 200, `{"data":[{"name":"hello","status":"active"}]}`)
	api.on("GET /baas/v1/projects/7/realtime", 200, `{"data":{"enabled":true}}`)
	res := call(t, e, "get_project_brief", map[string]any{"project": "7"})
	out := text(res)
	for _, want := range []string{"https://abc.baas.example.test", "arianet/migrations", "verify_jwt", "octo/shop", "avatars", "github", DocsLLMs, DocsLLMsFull, DocsBuildWithAI, StarterAgents} {
		if !strings.Contains(out, want) {
			t.Errorf("brief lacks %q", want)
		}
	}
	if strings.Contains(out, "s3cret") || strings.Contains(out, "ghp_") {
		t.Fatal("brief leaked a secret")
	}
}

func TestServerPowerConfirmsAndCreateServerPrices(t *testing.T) {
	e, api, panel := setup(t)
	api.on("GET /api/v1/servers/5", 200, `{"data":{"id":5,"hostname":"web-1","status":"active"}}`)
	api.on("POST /api/v1/servers/5/restart", 200, `{"data":{"message":"ok"}}`)
	first := call(t, e, "server_power", map[string]any{"server_id": 5, "action": "reboot"})
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || api.called("POST /api/v1/servers/5/restart") {
		t.Fatalf("reboot ran without a confirmation: %s", text(first))
	}
	done := call(t, e, "server_power", map[string]any{"server_id": 5, "action": "reboot", "confirm_token": tok})
	if done.IsError || !api.called("POST /api/v1/servers/5/restart") {
		t.Fatalf("reboot: %s", text(done))
	}

	api.on("GET /api/v1/plans/3", 200, `{"data":{"id":3,"name":"S1","cpu":{"size":1,"unit":"vCPU"},"prices":[{"code":"USD","monthly":"5"},{"code":"IRR","monthly":"4,500,000"}]}}`)
	res := call(t, e, "create_server", map[string]any{"plan_id": 3, "datacenter_id": 2, "os_id": 1, "hostname": "web-2"})
	if structured(t, res)["approval_required"] != true || *panel.requests[0].Amount != 450000 {
		t.Fatalf("create_server: %s", text(res))
	}
}

// A cloud server ordered through the generic tool is priced from the
// plan's monthly_price, times the number of servers (#1461).
func TestCloudCreateServerIsPricedFromThePlanTimesCount(t *testing.T) {
	e, api, panel := setup(t)
	api.on("GET /cloud/v1/plans", 200, `{"data":[{"id":17,"name":"S0","monthly_price":11333980,"currency":"IRR"},{"id":18,"name":"S1","vcpu":1,"ram_mb":1024,"disk_gb":15,"hourly_price":20852,"monthly_price":15221960,"currency":"IRR"}]}`)
	res := call(t, e, "call_api", map[string]any{"tool": "cloud_createServer", "arguments": map[string]any{
		"body": map[string]any{"name": "web", "plan_id": 18, "datacenter": "ovh-de", "image": "ubuntu-24.04", "count": 2}}})
	if len(panel.requests) != 1 {
		t.Fatalf("no approval filed: %s", text(res))
	}
	r := panel.requests[0]
	if r.Amount == nil || *r.Amount != 2*1522196 || !r.Billable {
		t.Fatalf("approval %+v", r)
	}
	if api.called("POST /cloud/v1/servers") {
		t.Fatal("ordered before the approval")
	}
	if r.Title != "ساخت سرور ابری" || strings.Contains(r.PriceText, "{") || !strings.Contains(r.PriceText, "پلن S1") ||
		!strings.Contains(r.PriceText, "۱٬۵۲۲٬۱۹۶") && !strings.Contains(r.PriceText, "1,522,196") || !strings.Contains(r.PriceText, "2 عدد") {
		t.Fatalf("approval text: %q / %q", r.Title, r.PriceText)
	}
}

// The project's endpoint unreachable (the hosted server abroad, #1497): the
// archive goes through the API, and the answer is success only once the
// deployment is ready and live.
func TestDeploySiteFallsBackToTheAPIUpload(t *testing.T) {
	allowPlainHTTP = true
	defer func() { allowPlainHTTP = false }()
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/sites", 200, `{"data":[{"name":"shop"}]}`)
	api.on("GET /baas/v1/projects/7/sites/shop", 200, `{"data":{"name":"shop","url":"https://shop.site.example.test"}}`)
	api.on("POST /baas/v1/projects/7/sites/shop/deployments", 201, `{"data":{"deployment":{"id":5},"upload":{"url":"http://127.0.0.1:1/up","method":"PUT"}}}`)
	api.on("PUT /baas/v1/projects/7/sites/shop/deployments/5/archive", 201, `{"data":{"deployment_id":5,"file_count":1,"bytes":20}}`)
	api.on("POST /baas/v1/projects/7/sites/shop/deployments/5/finalize", 200, `{"data":{"id":5,"status":"ready","live":true}}`)
	res := call(t, e, "deploy_site", map[string]any{"project": "7", "files": map[string]any{"index.html": "<h1>hi</h1>"}})
	if res.IsError || !strings.Contains(api.bodies["PUT /baas/v1/projects/7/sites/shop/deployments/5/archive"], "archive_base64") {
		t.Fatalf("got %s", text(res))
	}
}

// Both uploads failing: an error that says nothing was deployed, and the
// empty deployment is deleted instead of staying "uploading".
func TestDeploySiteNeverLeavesAnEmptyDeployment(t *testing.T) {
	allowPlainHTTP = true
	defer func() { allowPlainHTTP = false }()
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/sites", 200, `{"data":[{"name":"shop"}]}`)
	api.on("GET /baas/v1/projects/7/sites/shop", 200, `{"data":{"name":"shop"}}`)
	api.on("POST /baas/v1/projects/7/sites/shop/deployments", 201, `{"data":{"deployment":{"id":5},"upload":{"url":"http://127.0.0.1:1/up","method":"PUT"}}}`)
	api.on("PUT /baas/v1/projects/7/sites/shop/deployments/5/archive", 503, `{"code":"unavailable","error":"down"}`)
	api.on("DELETE /baas/v1/projects/7/sites/shop/deployments/5", 204, ``)
	res := call(t, e, "deploy_site", map[string]any{"project": "7", "files": map[string]any{"index.html": "<h1>hi</h1>"}})
	if !res.IsError || !strings.Contains(text(res), "NOT deployed") || !api.called("DELETE /baas/v1/projects/7/sites/shop/deployments/5") ||
		api.called("POST /baas/v1/projects/7/sites/shop/deployments/5/finalize") {
		t.Fatalf("got %s (calls %v)", text(res), api.calls)
	}
}

// A repository without the Arianet layout (#1497): the user is asked first,
// the template is committed only after their yes, then it connects.
func TestDeploySiteFromGitOffersTheTemplate(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/git", 200, `{"data":null}`)
	api.on("GET /baas/v1/projects/7/git/providers", 200, `{"providers":[{"provider":"github","oauth":true}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[{"id":17,"provider":"github","status":"active"}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts/17/detect", 200, `{"framework":"static","output_dir":".","site_name":"shop",
		"template":{"needed":true,"branch":"main","add":["arianet/README.md","arianet/config.toml"],"keep":["index.html"],"layout":{}}}`)
	args := map[string]any{"project": "7", "git": map[string]any{"repo": "octo/shop", "branch": "main"}}
	first := call(t, e, "deploy_site", args)
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || !strings.Contains(text(first), "arianet/config.toml") || api.called("POST /baas/v1/projects/7/git/accounts/17/template") ||
		api.called("PUT /baas/v1/projects/7/git") {
		t.Fatalf("expected the question first: %s", text(first))
	}
	api.on("POST /baas/v1/projects/7/git/accounts/17/template", 200, `{"template":{"needed":true,"branch":"main","add":["arianet/README.md","arianet/config.toml"],"commit":"abc","layout":{"arianet/migrations/":"sql"}}}`)
	api.on("PUT /baas/v1/projects/7/git", 201, `{"data":{"repo":"octo/shop","site":{"name":"shop"}}}`)
	api.on("POST /baas/v1/projects/7/git/deployments", 202, `{"data":{"id":88,"status":"queued"}}`)
	args["confirm_token"] = tok
	done := call(t, e, "deploy_site", args)
	if done.IsError || !api.called("POST /baas/v1/projects/7/git/accounts/17/template") || !strings.Contains(text(done), "template") {
		t.Fatalf("got %s", text(done))
	}
	if !strings.Contains(api.bodies["PUT /baas/v1/projects/7/git"], `"output_dir":"."`) {
		t.Fatalf("connect body %s", api.bodies["PUT /baas/v1/projects/7/git"])
	}
}

// A user without a repository (#1497): asked first, then the repository is
// made, templated, connected and deployed.
func TestCreateRepositoryAsksThenCreates(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/git/providers", 200, `{"providers":[{"provider":"github","oauth":true}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[{"id":17,"provider":"github","status":"active"}]}`)
	args := map[string]any{"project": "7", "name": "my-shop"}
	first := call(t, e, "create_repository", args)
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || api.called("POST /baas/v1/projects/7/git/accounts/17/repositories") {
		t.Fatalf("expected a question first: %s", text(first))
	}
	api.on("POST /baas/v1/projects/7/git/accounts/17/repositories", 201, `{"data":{"repo":"octo/my-shop","web_url":"https://github.com/octo/my-shop","template":{"add":["index.html"]},"deployment":{"id":91,"status":"queued"}}}`)
	args["confirm_token"] = tok
	done := call(t, e, "create_repository", args)
	if done.IsError || !strings.Contains(text(done), "deployment: 91") || !strings.Contains(api.bodies["POST /baas/v1/projects/7/git/accounts/17/repositories"], `"private":true`) {
		t.Fatalf("got %s", text(done))
	}
}

// No linked GitHub account (#1507): create_repository answers the one-click
// link to show (before asking anything), and a GitHub that refuses the
// creation answers the app's install step, never "create it by hand".
func TestCreateRepositoryWithoutALinkedAccountGivesTheLink(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/git/providers", 200, `{"providers":[{"provider":"github","oauth":true,"link_url":"https://panel.example/baas/projects/7/git?link=github"}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[]}`)
	args := map[string]any{"project": "7", "name": "my-shop"}
	res := call(t, e, "create_repository", args)
	st := structured(t, res)
	if res.IsError || st["action_required"] != "link_git_account" || st["link_url"] != "https://panel.example/baas/projects/7/git?link=github" ||
		st["confirm_token"] != nil || strings.Contains(text(res), "New repository") {
		t.Fatalf("got %s %v", text(res), st)
	}

	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[{"id":17,"provider":"github","status":"active"}]}`)
	first := call(t, e, "create_repository", args)
	args["confirm_token"], _ = structured(t, first)["confirm_token"].(string)
	api.on("POST /baas/v1/projects/7/git/accounts/17/repositories", 422, `{"code":"repository_create_permission","error":"no","install_url":"https://github.com/apps/ariaservice/installations/new","link_url":"https://panel.example/baas/projects/7/git?link=github"}`)
	res = call(t, e, "create_repository", args)
	if st := structured(t, res); st["action_required"] != "install_github_app" || !strings.Contains(text(res), "https://panel.example/baas/projects/7/git?link=github") ||
		strings.Contains(text(res), "New repository") {
		t.Fatalf("got %s", text(res))
	}
}

// write_files commits and points at the deployment; a refused write says
// nothing was committed.
func TestWriteFilesCommitsAndDeploys(t *testing.T) {
	e, api, _ := setup(t)
	api.on("POST /baas/v1/projects/7/git/commits", 201, `{"data":{"commit":"abc","branch":"main","files":["index.html"],"deployment":{"id":92}}}`)
	args := map[string]any{"project": "7", "message": "shop", "files": map[string]any{"index.html": "<h1>Shop</h1>"}}
	res := call(t, e, "write_files", args)
	if tok, _ := structured(t, res)["confirm_token"].(string); tok != "" {
		args["confirm_token"] = tok
		res = call(t, e, "write_files", args)
	}
	if res.IsError || !strings.Contains(text(res), "deployment: 92") || !strings.Contains(api.bodies["POST /baas/v1/projects/7/git/commits"], "Shop") {
		t.Fatalf("got %s", text(res))
	}
}

// A failed deployment answers its step and the end of its log.
func TestDeployStatusOfAFailedBuildHasTheLog(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/git/deployments/5", 200, `{"data":{"id":5,"status":"failed","stage":"build","error_code":"build_failed","site":"shop"}}`)
	api.on("GET /baas/v1/projects/7/git/deployments/5/logs", 200, `{"data":{"text":"npm ERR! missing script: build\n","next_offset":30,"done":true}}`)
	res := call(t, e, "deploy_status", map[string]any{"project": "7", "deployment": "5"})
	if !strings.Contains(text(res), "missing script") || !strings.Contains(text(res), "do not tell the user") {
		t.Fatalf("got %s", text(res))
	}
}

// write_files works on a project without any connection (the backend makes
// the Arianet repository), deletes in the same commit and answers the
// version (#1508).
func TestWriteFilesDeletesAndAnswersTheVersion(t *testing.T) {
	e, api, _ := setup(t)
	api.on("POST /baas/v1/projects/7/git/commits", 201, `{"data":{"commit":"0123456789abcdef","branch":"main","files":["index.html"],`+
		`"version":{"sha":"0123456789abcdef","short_sha":"0123456"},"deployment":{"id":93}}}`)
	args := map[string]any{"project": "7", "message": "tidy", "delete": []any{"old.html"}}
	res := call(t, e, "write_files", args)
	if tok, _ := structured(t, res)["confirm_token"].(string); tok != "" {
		args["confirm_token"] = tok
		res = call(t, e, "write_files", args)
	}
	body := api.bodies["POST /baas/v1/projects/7/git/commits"]
	if res.IsError || !strings.Contains(body, `"delete":["old.html"]`) || !strings.Contains(body, `"files":{}`) {
		t.Fatalf("got %s / body %s", text(res), body)
	}
	if !strings.Contains(text(res), "version 0123456") || !strings.Contains(text(res), "deployment: 93") {
		t.Fatalf("no version or deployment: %s", text(res))
	}
	if r := call(t, e, "write_files", map[string]any{"project": "7"}); !r.IsError {
		t.Fatal("nothing to write must be refused")
	}
}

func TestWriteFilesRepoFullSaysNothingWasCommitted(t *testing.T) {
	e, api, _ := setup(t)
	api.on("POST /baas/v1/projects/7/git/commits", 413, `{"code":"code_repo_full","error":"the repository would be larger than the plan's 50 MB"}`)
	res := call(t, e, "write_files", map[string]any{"project": "7", "files": map[string]any{"a.txt": "x"}})
	if !res.IsError || !strings.Contains(text(res), "50 MB") || !strings.Contains(text(res), "Nothing was committed") {
		t.Fatalf("got %s", text(res))
	}
}

func TestListVersionsAndDiff(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/code/versions", 200, `{"data":[{"sha":"aaaa1111","short_sha":"aaaa111","message":"Add cart","live":true}],"next_before":"bbbb2222"}`)
	res := call(t, e, "list_versions", map[string]any{"project": "7", "limit": 5, "before": "cccc3333"})
	if res.IsError || !strings.Contains(text(res), "Add cart") || !strings.Contains(text(res), "bbbb2222") {
		t.Fatalf("got %s", text(res))
	}
	if q := api.lastQuery("GET /baas/v1/projects/7/code/versions"); q != "before=cccc3333&limit=5" {
		t.Fatalf("query %q", q)
	}
	if r := call(t, e, "list_versions", map[string]any{"project": "7", "before": "../x"}); !r.IsError {
		t.Fatal("a bad sha must be refused")
	}
	api.on("GET /baas/v1/projects/7/code/diff", 200, `{"data":{"from":"bbbb2222","to":"aaaa1111","files":[{"path":"index.html","change":"modified","patch":"@@ -1 +1 @@\n-old\n+new"}],"truncated":false}}`)
	res = call(t, e, "get_version_diff", map[string]any{"project": "7", "to": "aaaa1111"})
	if res.IsError || !strings.Contains(text(res), "+new") || api.lastQuery("GET /baas/v1/projects/7/code/diff") != "to=aaaa1111" {
		t.Fatalf("got %s", text(res))
	}
}

// read_code reads a file, and a path that is no file as a directory.
func TestReadCodeFileThenTree(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/code/file", 200, `{"data":{"path":"index.html","size":13,"binary":false,"content":"<h1>Shop</h1>"}}`)
	res := call(t, e, "read_code", map[string]any{"project": "7", "path": "index.html"})
	if res.IsError || !strings.Contains(text(res), "<h1>Shop</h1>") || api.lastQuery("GET /baas/v1/projects/7/code/file") != "path=index.html" {
		t.Fatalf("got %s", text(res))
	}
	api.routes = map[string]route{}
	api.on("GET /baas/v1/projects/7/code/tree", 200, `{"data":{"ref":"aaaa1111","entries":[{"path":"arianet/functions/hello/index.ts","size":120}]}}`)
	res = call(t, e, "read_code", map[string]any{"project": "7", "path": "arianet/functions", "ref": "main"})
	if res.IsError || !strings.Contains(text(res), "hello/index.ts") {
		t.Fatalf("got %s", text(res))
	}
	if q := api.lastQuery("GET /baas/v1/projects/7/code/tree"); q != "path=arianet%2Ffunctions&ref=main" {
		t.Fatalf("tree query %q", q)
	}
}

func TestExportCodeGivesTheLink(t *testing.T) {
	e, api, _ := setup(t)
	api.on("POST /baas/v1/projects/7/code/export", 200, `{"data":{"url":"https://abc.baas.example.test/sites/v1/download/x.zip","filename":"shop.zip","bytes":2048,"expires_at":"2026-12-01T12:00:00Z"}}`)
	res := call(t, e, "export_code", map[string]any{"project": "7"})
	if res.IsError || !strings.Contains(text(res), "download/x.zip") {
		t.Fatalf("got %s", text(res))
	}
	api.on("POST /baas/v1/projects/7/code/export", 403, `{"code":"code_export_not_in_plan","error":"no"}`)
	if res := call(t, e, "export_code", map[string]any{"project": "7"}); !res.IsError || !strings.Contains(text(res), "plan") {
		t.Fatalf("got %s", text(res))
	}
}

// rollback_version asks first, then restores the version as a new commit.
func TestRollbackVersionConfirmsThenRestores(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/code/versions/bbbb2222", 200, `{"data":{"sha":"bbbb2222","short_sha":"bbbb222","message":"Add cart","created_at":"2026-12-01T10:00:00Z","live":false}}`)
	args := map[string]any{"project": "7", "version": "bbbb2222"}
	first := call(t, e, "rollback_version", args)
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || api.called("POST /baas/v1/projects/7/code/versions/bbbb2222/restore") || !strings.Contains(text(first), "Add cart") {
		t.Fatalf("expected a confirmation first: %s", text(first))
	}
	api.on("POST /baas/v1/projects/7/code/versions/bbbb2222/restore", 201, `{"data":{"version":{"sha":"dddd4444","short_sha":"dddd444","restored_from":"bbbb2222"},"deployment":{"id":95}}}`)
	done := call(t, e, "rollback_version", map[string]any{"project": "7", "version": "bbbb2222", "confirm_token": tok})
	if done.IsError || !strings.Contains(text(done), "dddd444") || !strings.Contains(text(done), "deployment: 95") {
		t.Fatalf("got %s", text(done))
	}
}

func TestRollbackVersionRefusedWhenCodeIsOnGitHub(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/code/versions/bbbb2222", 200, `{"data":{"sha":"bbbb2222","short_sha":"bbbb222","live":false}}`)
	api.on("POST /baas/v1/projects/7/code/versions/bbbb2222/restore", 409, `{"code":"code_not_arianet","error":"no"}`)
	first := call(t, e, "rollback_version", map[string]any{"project": "7", "version": "bbbb2222"})
	tok, _ := structured(t, first)["confirm_token"].(string)
	done := call(t, e, "rollback_version", map[string]any{"project": "7", "version": "bbbb2222", "confirm_token": tok})
	if !done.IsError || !strings.Contains(text(done), "GitHub/GitLab") {
		t.Fatalf("got %s", text(done))
	}
}

// A project whose code is in its Arianet repository moves it, with its
// history, to the new GitHub repository instead of starting over (#1508).
func TestCreateRepositoryMovesTheArianetCode(t *testing.T) {
	e, api, _ := setup(t)
	api.on("GET /baas/v1/projects/7/git/providers", 200, `{"providers":[{"provider":"github","oauth":true}]}`)
	api.on("GET /baas/v1/projects/7/git/accounts", 200, `{"accounts":[{"id":17,"provider":"github","status":"active"}]}`)
	api.on("GET /baas/v1/projects/7/code", 200, `{"data":{"source":"arianet","repository":{"branch":"main","head":"aaaa1111","versions":4}}}`)
	args := map[string]any{"project": "7", "name": "my-shop"}
	first := call(t, e, "create_repository", args)
	tok, _ := structured(t, first)["confirm_token"].(string)
	if tok == "" || !strings.Contains(text(first), "push the code") {
		t.Fatalf("expected a question about moving the code: %s", text(first))
	}
	api.on("POST /baas/v1/projects/7/code/github", 200, `{"data":{"repo":"octo/my-shop","web_url":"https://github.com/octo/my-shop","pushed":4,"connection":{"provider":"github"}}}`)
	args["confirm_token"] = tok
	done := call(t, e, "create_repository", args)
	body := api.bodies["POST /baas/v1/projects/7/code/github"]
	if done.IsError || !strings.Contains(body, `"git_account_id":17`) || !strings.Contains(body, `"create":true`) || !strings.Contains(text(done), "octo/my-shop") {
		t.Fatalf("got %s / %s", text(done), body)
	}
	if api.called("POST /baas/v1/projects/7/git/accounts/17/repositories") {
		t.Fatal("the template repository must not be made when the code moves")
	}
}
