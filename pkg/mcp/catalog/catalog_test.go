package catalog

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func buildFixture(t *testing.T) *Catalog {
	t.Helper()
	gw, specs, err := ReadSpecDir("testdata/specs")
	if err != nil {
		t.Fatal(err)
	}
	cat, err := Build(gw, specs)
	if err != nil {
		t.Fatal(err)
	}
	if missing := Check(cat, gw, specs); len(missing) > 0 {
		t.Fatalf("fixture not covered: %v", missing)
	}
	return cat
}

// TestGolden pins the generator's whole output for a fixture spec: names,
// descriptions, input schemas, scopes, classes and price lookups.
func TestGolden(t *testing.T) {
	cat := buildFixture(t)
	got, err := json.MarshalIndent(cat, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "golden.json")
	if *update {
		if err := os.WriteFile(golden, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run go test ./pkg/mcp/catalog -update)", err)
	}
	if !bytes.Equal(bytes.TrimSpace(want), bytes.TrimSpace(got)) {
		t.Fatalf("generated catalog differs from %s; review and run go test ./pkg/mcp/catalog -update\n%s", golden, firstDiff(string(want), string(got)))
	}
}

func firstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) && i < len(bl); i++ {
		if al[i] != bl[i] {
			return "line " + itoa(i+1) + ":\n- " + al[i] + "\n+ " + bl[i]
		}
	}
	return "lengths differ"
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func tool(t *testing.T, cat *Catalog, name string) Tool {
	t.Helper()
	for _, x := range cat.Tools {
		if x.Name == name {
			return x
		}
	}
	t.Fatalf("no tool %s", name)
	return Tool{}
}

func TestFixtureTools(t *testing.T) {
	cat := buildFixture(t)
	cases := []struct {
		name, class string
		destructive bool
		scopes      string
	}{
		{"api_getBalance", ClassRead, false, "balance:read"},
		{"api_createServer", ClassBillable, false, "servers:write"},
		{"shop_listItems", ClassRead, false, "shop:read,shop:write"},
		{"shop_createItem", ClassBillable, false, "shop:write"},
		{"shop_quote", ClassRead, false, "shop:read,shop:write"},
		{"shop_deleteItem", ClassDestructive, true, "shop:write"},
		{"shop_itemAction", ClassDestructive, true, "shop:write"},
		{"shop_changeItemPlan", ClassBillable, false, "shop:write"},
		{"shop_postNotes", ClassWrite, false, "shop:write"},
		{"shop_getOpenAPI", ClassRead, false, ""},
	}
	for _, c := range cases {
		got := tool(t, cat, c.name)
		if got.Class != c.class || got.Destructive != c.destructive || strings.Join(got.Scopes, ",") != c.scopes {
			t.Errorf("%s: class %s destructive %v scopes %v; want %s %v %s (%s)", c.name, got.Class, got.Destructive, got.Scopes, c.class, c.destructive, c.scopes, got.Why)
		}
	}
	if !tool(t, cat, "shop_getOpenAPI").Public {
		t.Error("the openapi document is public")
	}
	if !tool(t, cat, "shop_revealItemKey").Reveal {
		t.Error("revealItemKey is a reveal")
	}
	if !tool(t, cat, "shop_streamEvents").Stream || !tool(t, cat, "shop_exportItems").Binary {
		t.Error("stream / binary not detected")
	}
	if tool(t, cat, "shop_consoleSocket").Unsupported == "" {
		t.Error("a WebSocket cannot run over MCP")
	}
	if !tool(t, cat, "api_createServer").Idempotency {
		t.Error("Idempotency-Key header not detected")
	}
	up := tool(t, cat, "shop_uploadFile")
	if up.Body == nil || !up.Body.Binary || !strings.Contains(string(up.InputSchema), `"body_file"`) {
		t.Errorf("binary upload body: %+v %s", up.Body, up.InputSchema)
	}

	// Inputs: path and query arguments, the body, a renamed collision.
	li := tool(t, cat, "shop_listItems")
	var sch struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	_ = json.Unmarshal(li.InputSchema, &sch)
	for _, k := range []string{"page", "query_body", "region"} {
		if sch.Properties[k] == nil {
			t.Errorf("listItems has no %s input: %s", k, li.InputSchema)
		}
	}
	if sch.Properties["confirm_token"] != nil {
		t.Error("a read tool takes no confirm_token")
	}
	ci := tool(t, cat, "shop_createItem")
	s := string(ci.InputSchema)
	if strings.Contains(s, `"id"`) || strings.Contains(s, "example") || !strings.Contains(s, "recursive Item") || !strings.Contains(s, `"confirm_token"`) {
		t.Errorf("createItem schema: read-only id dropped, examples dropped, cycle cut, confirm_token added: %s", s)
	}
	cs := tool(t, cat, "api_createServer")
	if !strings.Contains(string(cs.InputSchema), `"type":["string","null"]`) {
		t.Errorf("nullable not turned into a type list: %s", cs.InputSchema)
	}
	if strings.Contains(string(cs.InputSchema), "region") {
		t.Error("the legacy API has no regions")
	}

	// Prices.
	if p := tool(t, cat, "shop_createItem").Price; p == nil || p.Tool != "shop_quote" || !p.SendBody {
		t.Errorf("createItem priced by the sibling quote: %+v", p)
	}
	if p := tool(t, cat, "shop_changeItemPlan").Price; p == nil || p.Tool != "shop_listPlans" || p.Filter["code"] != "plan" {
		t.Errorf("changeItemPlan priced by its plan: %+v", p)
	}
	if !strings.Contains(tool(t, cat, "shop_createItem").Description, "COSTS MONEY") {
		t.Error("billable description must say so")
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		op          OpInfo
		class       string
		destructive bool
	}{
		{OpInfo{Method: "GET", Path: "/servers"}, ClassRead, false},
		{OpInfo{Method: "POST", Path: "/servers", Create: true}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/volumes", Responses: []string{"201", "402"}}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/accounts", Codes: []string{"insufficient_balance (402)"}}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/servers/{id}/renew", OperationID: "renewServer"}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/orders/{id}/pay-difference", OperationID: "payOrderDifference"}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/wallet/top-up"}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/servers/{id}/resize"}, ClassBillable, false},
		{OpInfo{Method: "PUT", Path: "/projects/{id}/plan"}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/messages", Permission: "sms:messages:send"}, ClassBillable, false},
		{OpInfo{Method: "PUT", Path: "/accounts/{id}/backups", Summary: "Turn the add-on on: charged for the rest of the term"}, ClassBillable, false},
		// A 402 alone does not make a DELETE a purchase: deleting stops the charges (#1468).
		{OpInfo{Method: "DELETE", Path: "/servers/{id}", Responses: []string{"402"}}, ClassDestructive, true},
		{OpInfo{Method: "DELETE", Path: "/servers/{id}", Codes: []string{"insufficient_balance"}}, ClassDestructive, true},
		// A DELETE that is an order path still is one.
		{OpInfo{Method: "DELETE", Path: "/orders/{id}", Create: true, Responses: []string{"402"}}, ClassBillable, true},
		{OpInfo{Method: "POST", Path: "/orders/{id}/cancel", OperationID: "cancelOrder"}, ClassBillable, true},
		{OpInfo{Method: "DELETE", Path: "/keys/{id}"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/servers/{id}/reinstall", OperationID: "reinstallServer"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/servers/{id}/power-off"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/projects/{id}/keys/rotate", OperationID: "rotateProjectKeys"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/projects/{id}/sql", Permission: "baas:sql:execute"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/servers/{id}/actions/{op}"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/backups/{id}/restore"}, ClassDestructive, true},
		{OpInfo{Method: "POST", Path: "/ssh-keys"}, ClassWrite, false},
		{OpInfo{Method: "PATCH", Path: "/projects/{id}", OperationID: "renameProject"}, ClassWrite, false},
		{OpInfo{Method: "POST", Path: "/quote"}, ClassRead, false},
		{OpInfo{Method: "POST", Path: "/servers/{id}/ip-quote", OperationID: "quoteIP"}, ClassRead, false},
		// A "quote" that may charge is not trusted as a read.
		{OpInfo{Method: "POST", Path: "/quote", Responses: []string{"402"}}, ClassBillable, false},
		{OpInfo{Method: "POST", Path: "/actions/{op}", OperationID: "quote"}, ClassDestructive, true},
	}
	for _, c := range cases {
		class, destructive, why := Classify(c.op)
		if class != c.class || destructive != c.destructive {
			t.Errorf("%s %s (%s): got %s/%v (%s), want %s/%v", c.op.Method, c.op.Path, c.op.OperationID, class, destructive, why, c.class, c.destructive)
		}
	}
}

func TestToolName(t *testing.T) {
	if got := ToolName("baas", "list Projects!"); got != "baas_list_Projects" {
		t.Errorf("got %q", got)
	}
	if got := ToolName("x", strings.Repeat("a", 80)); len(got) != 64 {
		t.Errorf("not cut to 64: %d", len(got))
	}
	if got := deriveOperationID("DELETE", "/blocked-recipients/{blockedRecipient}"); got != "deleteBlockedRecipientsByBlockedRecipient" {
		t.Errorf("got %q", got)
	}
}

func TestScanGateway(t *testing.T) {
	scopes := []byte(`package middleware
const (
	ScopeA = "a:read"
	ScopeB = "b:write"
	ScopeX = "x:read"
)`)
	specs := []byte(`package handler
var openAPIOnly = map[string]bool{"/openapi.json": true}
var XService = ServiceSpec{
	Key: "x",
	Grants: []ScopeGrant{{Scope: middleware.ScopeX, Actions: []string{"x:view"}}},
	PublicPaths: openAPIOnly,
	CreatePaths: map[string]bool{"/things": true},
}
var RelayedServices = []ServiceSpec{XService}`)
	router := []byte(`package router
func New() {
	reads := auth.Group("")
	reads.GET("/auth/me", authH.Me)
	reads.GET("/things/:id", middleware.RequireScope(middleware.ScopeA), h.Get)
	writes.POST("/things", middleware.RequireScope(middleware.ScopeB), limits.Create(), h.Create)
	r.GET("/health", limits.Public(), nil)
}`)
	gw, err := ScanGateway(specs, scopes, router)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(gw)
	want := `{"legacy":[{"method":"GET","path":"/auth/me"},{"method":"POST","path":"/things","scope":"b:write","create":true},{"method":"GET","path":"/things/{id}","scope":"a:read"}],"services":[{"key":"x","grants":[{"scope":"x:read","actions":["x:view"]}],"public_paths":["/openapi.json"],"create_paths":["/things"]}]}`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
}

// TestVendoredCatalog is the coverage check CI relies on: the embedded
// catalog is generated from the vendored specs as they are now, every
// operation of every spec has a tool, and every product and /api/v1 route
// of the gateway is covered.
func TestVendoredCatalog(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "specs")
	gw, specs, err := ReadSpecDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := Build(gw, specs)
	if err != nil {
		t.Fatal(err)
	}
	if missing := Check(cat, gw, specs); len(missing) > 0 {
		t.Fatalf("MCP coverage check failed, %d missing:\n  %s", len(missing), strings.Join(missing, "\n  "))
	}
	data, _ := json.MarshalIndent(cat, "", " ")
	if !bytes.Equal(append(data, '\n'), Embedded()) {
		t.Fatal("pkg/mcp/catalog/catalog.json is stale: run go generate ./pkg/mcp/... and commit it")
	}
	loaded, err := Load()
	if err != nil || len(loaded.Tools) != len(cat.Tools) {
		t.Fatalf("Load: %v", err)
	}
	seen := map[string]bool{}
	for _, tl := range cat.Tools {
		if seen[tl.Name] {
			t.Errorf("duplicate tool name %s", tl.Name)
		}
		seen[tl.Name] = true
		if len(tl.Name) > 64 || nonName.MatchString(tl.Name) {
			t.Errorf("invalid tool name %q", tl.Name)
		}
		if tl.Class == "" || tl.Description == "" || !json.Valid(tl.InputSchema) {
			t.Errorf("%s: incomplete", tl.Name)
		}
		if tl.Class == ClassRead && tl.Method != "GET" && !strings.Contains(tl.Why, "prices") {
			t.Errorf("%s: a %s classified read: %s", tl.Name, tl.Method, tl.Why)
		}
	}
	// Spot checks on the real APIs.
	for name, class := range map[string]string{
		"baas_createProject": ClassBillable, "cloud_createServer": ClassBillable, "vps_createServer": ClassBillable,
		"baremetal_createOrder": ClassBillable, "hosting_createAccount": ClassBillable, "api_createServer": ClassBillable,
		"baas_changeProjectPlan": ClassBillable, "baremetal_renewServer": ClassBillable, "sms_postMessages": ClassBillable,
		"baas_deleteProject": ClassDestructive, "api_deleteServer": ClassDestructive, "baas_runSQL": ClassDestructive,
		"api_listServers": ClassRead, "baas_listProjects": ClassRead, "baremetal_quote": ClassRead,
	} {
		got := ""
		for _, tl := range cat.Tools {
			if tl.Name == name {
				got = tl.Class
			}
		}
		if got != class {
			t.Errorf("%s: %q, want %s", name, got, class)
		}
	}
}
