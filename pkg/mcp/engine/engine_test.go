package engine_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// fakeCaller answers every call with {"data": []} and records it.
type fakeCaller struct{ calls []string }

func (f *fakeCaller) Call(ctx context.Context, p catalog.Product, region string, r engine.Request) (*engine.Response, error) {
	f.calls = append(f.calls, r.Method+" "+p.Prefix+r.Path)
	return &engine.Response{Status: 200, ContentType: "application/json", Body: []byte(`{"data":[]}`)}, nil
}

func (f *fakeCaller) BaseURL() string { return "https://api.example.test" }

func load(t *testing.T) *catalog.Catalog {
	t.Helper()
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func newEngine(t *testing.T, opts engine.Options) *engine.Engine {
	t.Helper()
	e, err := engine.New(load(t), &fakeCaller{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type rpc struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *engine.RPCError `json:"error,omitempty"`
}

func answer(ctx context.Context, e *engine.Engine, line []byte) []byte {
	var m rpc
	if err := json.Unmarshal(line, &m); err != nil {
		return nil
	}
	res, rerr := e.Handle(ctx, m.Method, m.Params)
	out := rpc{JSONRPC: "2.0", ID: m.ID, Error: rerr}
	if rerr == nil {
		out.Result, _ = json.Marshal(res)
	}
	b, _ := json.Marshal(out)
	return b
}

// overStdio frames requests as newline-delimited JSON-RPC over a pipe.
func overStdio(t *testing.T, e *engine.Engine, requests ...string) []json.RawMessage {
	t.Helper()
	inR, inW := io.Pipe()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(inR)
		sc.Buffer(make([]byte, 1<<20), 32<<20)
		for sc.Scan() {
			out.Write(append(answer(context.Background(), e, sc.Bytes()), '\n'))
		}
	}()
	for _, r := range requests {
		if _, err := io.WriteString(inW, r+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	_ = inW.Close()
	<-done
	var results []json.RawMessage
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m rpc
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdio answer %q: %v", line, err)
		}
		results = append(results, m.Result)
	}
	return results
}

// overHTTP posts each request to a streamable-HTTP-like endpoint.
func overHTTP(t *testing.T, e *engine.Engine, requests ...string) []json.RawMessage {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(answer(r.Context(), e, b))
	}))
	defer srv.Close()
	var results []json.RawMessage
	for _, req := range requests {
		resp, err := http.Post(srv.URL+"/mcp", "application/json", strings.NewReader(req))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var m rpc
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("http answer %q: %v", b, err)
		}
		results = append(results, m.Result)
	}
	return results
}

func TestToolsListIsTheSameOverEveryTransport(t *testing.T) {
	cases := map[string]engine.Options{
		"cli defaults":   {Tools: "meta", Files: nil},
		"all tools":      {Tools: "all"},
		"remote reading": {Tools: "meta", ExplicitAnnotations: true, Filter: engine.Filter{Scopes: []string{"baas:projects:read", "servers:read"}, Classes: engine.ReadOnlyClasses}},
		"remote all":     {Tools: "all", ExplicitAnnotations: true, Filter: engine.Filter{Scopes: []string{"baas:projects:read", "baas:projects:manage"}, Products: []string{"baas"}}},
	}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			direct, _ := json.Marshal(newEngine(t, opts).ListTools())
			stdio := overStdio(t, newEngine(t, opts), list)[0]
			web := overHTTP(t, newEngine(t, opts), list)[0]
			if !bytes.Equal(direct, stdio) || !bytes.Equal(direct, web) {
				t.Fatalf("tools/list differs by transport:\ndirect %d bytes\nstdio  %d bytes\nhttp   %d bytes", len(direct), len(stdio), len(web))
			}
			if len(direct) < 100 {
				t.Fatalf("no tools: %s", direct)
			}
		})
	}
}

type listed struct {
	Tools []struct {
		Name        string          `json:"name"`
		Annotations map[string]any  `json:"annotations"`
		InputSchema json.RawMessage `json:"inputSchema"`
	} `json:"tools"`
}

func tools(t *testing.T, e *engine.Engine) listed {
	t.Helper()
	b, _ := json.Marshal(e.ListTools())
	var l listed
	if err := json.Unmarshal(b, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestExplicitAnnotationsCarryAllFourHints(t *testing.T) {
	e := newEngine(t, engine.Options{Tools: "all", ExplicitAnnotations: true})
	for _, tl := range tools(t, e).Tools {
		for _, h := range []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"} {
			if _, ok := tl.Annotations[h].(bool); !ok {
				t.Fatalf("%s lacks %s: %v", tl.Name, h, tl.Annotations)
			}
		}
	}
	got := map[string]map[string]any{}
	for _, tl := range tools(t, e).Tools {
		got[tl.Name] = tl.Annotations
	}
	read := got["baas_listProjects"]
	if read["readOnlyHint"] != true || read["destructiveHint"] != false || read["idempotentHint"] != true || read["openWorldHint"] != true {
		t.Fatalf("read tool hints: %v", read)
	}
	if s := got["search_api"]; s["readOnlyHint"] != true || s["openWorldHint"] != false {
		t.Fatalf("search_api hints: %v", s)
	}
	// Without the option only the hints that differ from the defaults.
	plain := tools(t, newEngine(t, engine.Options{Tools: "all"}))
	for _, tl := range plain.Tools {
		if tl.Name == "baas_listProjects" && len(tl.Annotations) != 1 {
			t.Fatalf("default hints changed: %v", tl.Annotations)
		}
	}
}

func TestFilterByScopesProductsAndClasses(t *testing.T) {
	e := newEngine(t, engine.Options{Tools: "all", Filter: engine.Filter{Scopes: []string{"baas:projects:read"}, Classes: engine.ReadOnlyClasses}})
	names := e.ToolNames()
	if len(names) < 5 {
		t.Fatalf("too few tools: %v", names)
	}
	for _, n := range names {
		tl := e.Tool(n)
		if tl.Class != catalog.ClassRead {
			t.Fatalf("%s is %s", n, tl.Class)
		}
		if tl.Gen != nil && !contains(tl.Scopes, "baas:projects:read") && !tl.Gen.Public {
			t.Fatalf("%s needs %v", n, tl.Scopes)
		}
	}
	if e.Tool("api_listTokens") != nil || e.Tool("baas_createProject") != nil {
		t.Fatal("a tool beyond the granted scopes is served")
	}

	// Meta: call_api is read-only and refuses what the filter does not allow.
	m := newEngine(t, engine.Options{Tools: "meta", ExplicitAnnotations: true, Filter: engine.Filter{Scopes: []string{"baas:projects:read", "baas:projects:manage"}, Classes: engine.ReadOnlyClasses}})
	for _, tl := range tools(t, m).Tools {
		if tl.Name == "call_api" && tl.Annotations["readOnlyHint"] != true {
			t.Fatalf("call_api hints: %v", tl.Annotations)
		}
	}
	res, rerr := m.CallTool(context.Background(), json.RawMessage(`{"name":"call_api","arguments":{"tool":"baas_createProject","arguments":{"body":{"name":"x"}}}}`))
	if rerr != nil || !res.IsError || !strings.Contains(res.Content[0]["text"].(string), "not available") {
		t.Fatalf("call_api ran a refused tool: %+v %v", res, rerr)
	}
	res, _ = m.CallTool(context.Background(), json.RawMessage(`{"name":"search_api","arguments":{"query":"project"}}`))
	if strings.Contains(res.Content[0]["text"].(string), `"class": "write"`) {
		t.Fatal("search_api lists refused tools")
	}
}

func TestWithoutFilesNoLocalPaths(t *testing.T) {
	e := newEngine(t, engine.Options{Tools: "all"})
	if e.Tool("baas_uploadObject") != nil {
		t.Fatal("an upload that needs a local file is served without Files")
	}
	for _, tl := range tools(t, e).Tools {
		if bytes.Contains(tl.InputSchema, []byte(`"save_to"`)) || bytes.Contains(tl.InputSchema, []byte(`"body_file"`)) {
			t.Fatalf("%s offers a local path: %s", tl.Name, tl.InputSchema)
		}
	}
}

func TestConfirmationTokenFlow(t *testing.T) {
	c := &fakeCaller{}
	e, err := engine.New(load(t), c, engine.Options{Tools: "all"})
	if err != nil {
		t.Fatal(err)
	}
	call := func(args string) *engine.ToolResult {
		res, rerr := e.CallTool(context.Background(), json.RawMessage(`{"name":"api_deleteSshKey","arguments":`+args+`}`))
		if rerr != nil {
			t.Fatal(rerr.Message)
		}
		return res
	}
	first := call(`{"id":"5"}`)
	sc, _ := first.StructuredContent.(map[string]any)
	tok, _ := sc["confirm_token"].(string)
	if sc["confirmation_required"] != true || tok == "" || len(c.calls) != 0 {
		t.Fatalf("no confirmation asked: %+v", first)
	}
	if res := call(`{"id":"6","confirm_token":"` + tok + `"}`); !res.IsError || len(c.calls) != 0 {
		t.Fatal("a token for other arguments was accepted")
	}
	second := call(`{"id":"5","confirm_token":"` + tok + `"}`)
	if second.IsError || len(c.calls) != 1 || c.calls[0] != "DELETE /api/v1/ssh-keys/5" {
		t.Fatalf("approved call: %+v %v", second, c.calls)
	}
	if res := call(`{"id":"5","confirm_token":"` + tok + `"}`); !res.IsError || len(c.calls) != 1 {
		t.Fatal("a token was redeemed twice")
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
