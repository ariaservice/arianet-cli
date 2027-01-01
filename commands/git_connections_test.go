package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/spf13/cobra"
)

// Account git connections (arianet-infra-tasks#5898): arianet git
// connections, paas repository connect --git-connection and baas git connect
// --git-connection against a fake BaaS API that records
// "METHOD /path?query body".

const gitConnOcto = `{"id":17,"provider":"github","login":"octo","name":"Octo Cat","host":"github.com","status":"active","shared":true,
	"mine":true,"actor_id":1001,"can_manage":true,"installations":2,"created_at":"2026-12-30T08:00:00Z",
	"used_by":[{"kind":"baas_project","project_id":42,"name":"shop"},{"kind":"app_service","app":"api","service":"web"}]}`

const gitConnLab = `{"id":18,"provider":"gitlab","login":"ana","name":"Ana","host":"gitlab.com","status":"needs_reauth","shared":false,
	"mine":false,"actor_id":1002,"can_manage":false,"installations":0,"created_at":"2026-12-29T08:00:00Z","used_by":[]}`

type gitConnFake struct {
	mu       sync.Mutex
	got      []string
	lists    []string // GET /git/connections answers in turn (the last repeats)
	inUse    bool     // DELETE without confirm answers 409
	repoHook bool     // the repository answer's webhook_registered
	emptyApp bool     // GET /apps/shop answers an app without services
}

func (f *gitConnFake) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.got
	f.got = nil
	return got
}

func newGitConnFake(t *testing.T, output string) *gitConnFake {
	f := &gitConnFake{lists: []string{`{"connections":[` + gitConnOcto + `,` + gitConnLab + `]}`}}
	oldPoll, oldOpen, oldUsable := gitConnectPoll, openBrowser, browserUsable
	gitConnectPoll = time.Millisecond
	openBrowser = func(string) error { t.Error("the browser was opened"); return nil }
	browserUsable = func() bool { return true }
	t.Cleanup(func() { gitConnectPoll, openBrowser, browserUsable = oldPoll, oldOpen, oldUsable })
	productTestServer(t, output, api.BaaSPrefix+"|"+api.PaaSPrefix, func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, api.BaaSPrefix), api.PaaSPrefix)
		raw, _ := io.ReadAll(r.Body)
		line := r.Method + " " + path
		if r.URL.RawQuery != "" {
			line += "?" + r.URL.RawQuery
		}
		if len(raw) > 0 {
			var body any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&body); err != nil {
				t.Errorf("%s: body %q: %v", line, raw, err)
			}
			line += " " + fmt.Sprint(body)
		}
		f.mu.Lock()
		f.got = append(f.got, line)
		f.mu.Unlock()
		answer := func(status int, body string) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
		switch {
		case r.Method == http.MethodGet && path == "/git/connections":
			f.mu.Lock()
			next := f.lists[0]
			if len(f.lists) > 1 {
				f.lists = f.lists[1:]
			}
			f.mu.Unlock()
			answer(200, next)
		case r.Method == http.MethodPost && path == "/git/connections/oauth/start":
			answer(200, `{"authorize_url":"https://github.com/login/oauth/authorize?client_id=x&state=s1","state":"s1","expires_in":1}`)
		case r.Method == http.MethodPatch && path == "/git/connections/17":
			answer(200, `{"connection":`+strings.Replace(gitConnOcto, `"shared":true`, `"shared":false`, 1)+`}`)
		case r.Method == http.MethodDelete && path == "/git/connections/17":
			if f.inUse && r.URL.Query().Get("confirm") != "true" {
				answer(409, `{"code":"git_account_in_use","error":"The connection is in use.","used_by":[{"kind":"baas_project","project_id":42,"name":"shop"}]}`)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case path == "/git/connections/17/repos":
			answer(200, `{"repos":[{"repo":"acme/shop","name":"shop","private":true,"default_branch":"main","updated_at":"2026-12-01T00:00:00Z",
				"web_url":"https://github.com/acme/shop","can_connect":true}],"next_page":2}`)
		case path == "/git/connections/17/branches":
			answer(200, `{"branches":[{"name":"main","default":true},{"name":"dev","default":false}]}`)
		case r.Method == http.MethodGet && path == "/apps/shop" && f.emptyApp:
			answer(200, `{"data":{"id":1,"name":"shop","status":"active","url":"https://shop.paas.arianet.app","services":[]}}`)
		case r.Method == http.MethodPost && path == "/apps/shop/services":
			f.emptyApp = false
			answer(201, `{"data":{"id":3,"name":"web","kind":"web","status":"created","cpu_millis":500,"memory_mb":512}}`)
		case r.Method == http.MethodGet && path == "/apps/shop":
			answer(200, `{"data":{"id":1,"name":"shop","status":"active","url":"https://shop.paas.arianet.app","services":[{"id":3,"name":"web","kind":"web","status":"running"}]}}`)
		case r.Method == http.MethodPut && path == "/apps/shop/services/web/repository":
			answer(200, fmt.Sprintf(`{"data":{"repo_url":"https://github.com/acme/shop","branch":"main","auto_deploy":true,"private":false,
				"token_hint":null,"webhook":{"url":"https://baas.example/apps/v1/hooks/k","secret":"whsec"},"git_account":{"id":17,"provider":"github","login":"octo","status":"active"},
				"webhook_registered":%t,"commit_status":false,"created_at":"2026-12-30T08:00:00Z","updated_at":"2026-12-30T08:00:00Z"}}`, f.repoHook))
		case r.Method == http.MethodPost && path == "/apps/shop/services/web/builds":
			answer(202, `{"data":{"id":17,"service_id":3,"status":"queued","source":"git"}}`)
		case r.Method == http.MethodPut && path == "/projects/12/git":
			answer(201, `{"data":{"provider":"github","repo":"acme/shop","auth":"oauth","git_account":{"id":17,"login":"octo"},"status":"active","webhook":{"registered":true}}}`)
		default:
			t.Errorf("unexpected %s", line)
			answer(404, `{"error":"Not found.","code":"not_found"}`)
		}
	})
	return f
}

// runErrCaptured runs cmd and returns its stdout and error.
func runErrCaptured(t *testing.T, cmd *cobra.Command, args ...string) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout = w
	devNull, _ := os.Open(os.DevNull)
	os.Stderr = devNull
	var out []byte
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, _ = io.ReadAll(r)
	}()
	cmd.SetArgs(args)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	runErr := cmd.Execute()
	_ = w.Close()
	wg.Wait()
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = devNull.Close()
	return string(out), runErr
}

func stdinText(t *testing.T, text string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, text)
	_ = w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old })
}

func TestGitConnectionsList(t *testing.T) {
	f := newGitConnFake(t, "table")
	out := runCaptured(t, newGitCmd(), "connections", "list")
	for _, want := range []string{"octo", "github.com", "needs_reauth", "BaaS project #42 (shop), app api/web", "USED BY", "SHARED"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	if got := f.take(); len(got) != 1 || got[0] != "GET /git/connections" {
		t.Errorf("sent %q", got)
	}
}

func TestGitConnectionsListJSONIsTheAnswer(t *testing.T) {
	newGitConnFake(t, "json")
	out := runCaptured(t, newGitCmd(), "connections", "list")
	var v struct {
		Connections []gitConnection `json:"connections"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || len(v.Connections) != 2 || v.Connections[0].Login != "octo" {
		t.Errorf("json %q: %v", out, err)
	}
}

func TestGitConnectionsConnectWaitsForTheNewConnection(t *testing.T) {
	for _, c := range []struct {
		flags  []string
		intent string
		opens  bool
	}{
		{nil, "authorize", true},
		{[]string{"--install"}, "install", true},
		{[]string{"--add-account", "--no-browser"}, "add_account", false},
	} {
		f := newGitConnFake(t, "table")
		f.lists = []string{`{"connections":[` + gitConnLab + `]}`, `{"connections":[` + gitConnLab + `]}`, `{"connections":[` + gitConnLab + `,` + gitConnOcto + `]}`}
		var opened []string
		openBrowser = func(u string) error { opened = append(opened, u); return nil }
		out := runCaptured(t, newGitCmd(), append([]string{"connections", "connect", "github"}, c.flags...)...)
		if !strings.Contains(out, "Linked github identity octo (connection #17)") {
			t.Errorf("%v: output:\n%s", c.flags, out)
		}
		got := f.take()
		want := "POST /git/connections/oauth/start map[intent:" + c.intent + " provider:github return_to:/users/git-connections]"
		if len(got) != 4 || got[0] != "GET /git/connections" || got[1] != want || got[3] != "GET /git/connections" {
			t.Errorf("%v: sent %q", c.flags, got)
		}
		if c.opens != (len(opened) == 1) || (c.opens && !strings.HasPrefix(opened[0], "https://github.com/login/oauth/authorize")) {
			t.Errorf("%v: opened %q", c.flags, opened)
		}
	}
}

func TestGitConnectionsConnectSeesARelink(t *testing.T) {
	f := newGitConnFake(t, "table")
	relinked := strings.Replace(gitConnLab, `"needs_reauth"`, `"active"`, 1)
	f.lists = []string{`{"connections":[` + gitConnLab + `]}`, `{"connections":[` + relinked + `]}`}
	out := runCaptured(t, newGitCmd(), "connections", "connect", "gitlab", "--no-browser")
	if !strings.Contains(out, "Linked again gitlab identity ana (connection #18)") {
		t.Errorf("output:\n%s", out)
	}
}

func TestGitConnectionsConnectOpensNoBrowserWithoutATerminal(t *testing.T) {
	f := newGitConnFake(t, "table")
	browserUsable = func() bool { return false }
	f.lists = []string{`{"connections":[]}`, `{"connections":[` + gitConnOcto + `]}`}
	// openBrowser fails the test when called.
	out := runCaptured(t, newGitCmd(), "connections", "connect", "github")
	if !strings.Contains(out, "connection #17") {
		t.Errorf("output:\n%s", out)
	}
}

func TestGitConnectionsConnectTimesOut(t *testing.T) {
	newGitConnFake(t, "table")
	_, err := runErrCaptured(t, newGitCmd(), "connections", "connect", "github", "--no-browser")
	if err == nil || !strings.Contains(err.Error(), "no new connection appeared") {
		t.Errorf("err = %v", err)
	}
}

func TestGitConnectionsConnectNoWait(t *testing.T) {
	f := newGitConnFake(t, "table")
	runCaptured(t, newGitCmd(), "connections", "connect", "github", "--no-browser", "--no-wait")
	if got := f.take(); len(got) != 1 || !strings.HasPrefix(got[0], "POST /git/connections/oauth/start") {
		t.Errorf("sent %q", got)
	}
}

func TestGitConnectionsDisconnect(t *testing.T) {
	f := newGitConnFake(t, "table")
	out := runCaptured(t, newGitCmd(), "connections", "disconnect", "17")
	if got := f.take(); len(got) != 1 || got[0] != "DELETE /git/connections/17" || !strings.Contains(out, "#17 unlinked") {
		t.Errorf("sent %q, output %s", got, out)
	}

	// In use: the user is asked, then the delete is confirmed.
	f.inUse = true
	stdinText(t, "y\n")
	runCaptured(t, newGitCmd(), "connections", "disconnect", "17")
	if got := f.take(); len(got) != 2 || got[0] != "DELETE /git/connections/17" || got[1] != "DELETE /git/connections/17?confirm=true" {
		t.Errorf("sent %q", got)
	}

	// In use and declined: nothing is unlinked.
	stdinText(t, "n\n")
	out = runCaptured(t, newGitCmd(), "connections", "disconnect", "17")
	if got := f.take(); len(got) != 1 || !strings.Contains(out, "Cancelled") {
		t.Errorf("sent %q, output %s", got, out)
	}

	// --yes confirms up front.
	runCaptured(t, newGitCmd(), "connections", "disconnect", "17", "--yes")
	if got := f.take(); len(got) != 1 || got[0] != "DELETE /git/connections/17?confirm=true" {
		t.Errorf("sent %q", got)
	}
}

func TestGitConnectionsShareReposBranches(t *testing.T) {
	f := newGitConnFake(t, "table")
	out := runCaptured(t, newGitCmd(), "connections", "share", "17", "--off")
	if got := f.take(); len(got) != 1 || got[0] != "PATCH /git/connections/17 map[shared:false]" || !strings.Contains(out, "yours only") {
		t.Errorf("sent %q, output %s", got, out)
	}
	runCaptured(t, newGitCmd(), "connections", "share", "17", "--on")
	if got := f.take(); len(got) != 1 || got[0] != "PATCH /git/connections/17 map[shared:true]" {
		t.Errorf("sent %q", got)
	}
	out = runCaptured(t, newGitCmd(), "connections", "repos", "17", "--query", "shop")
	if got := f.take(); len(got) != 1 || got[0] != "GET /git/connections/17/repos?q=shop" || !strings.Contains(out, "acme/shop") || !strings.Contains(out, "--page 2") {
		t.Errorf("sent %q, output %s", got, out)
	}
	out = runCaptured(t, newGitCmd(), "connections", "branches", "17", "--repo", "acme/shop")
	if got := f.take(); len(got) != 1 || got[0] != "GET /git/connections/17/branches?repo=acme%2Fshop" || !strings.Contains(out, "default") {
		t.Errorf("sent %q, output %s", got, out)
	}
}

func TestGitConnectionsRefusals(t *testing.T) {
	f := newGitConnFake(t, "table")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"connections", "connect", "bitbucket"}, "github or gitlab"},
		{[]string{"connections", "connect", "github", "--install", "--add-account"}, "not both"},
		{[]string{"connections", "disconnect", "abc"}, "invalid git connection ID"},
		{[]string{"connections", "share", "17"}, "--on or --off"},
		{[]string{"connections", "share", "17", "--on", "--off"}, "--on or --off"},
		{[]string{"connections", "branches", "17"}, "--repo is required"},
		{[]string{"connections", "branches", "17", "--repo", "shop"}, "expected owner/name"},
	} {
		if _, err := runErrCaptured(t, newGitCmd(), c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
		if got := f.take(); len(got) != 0 {
			t.Errorf("%v: sent %q", c.args, got)
		}
	}
}

func TestPaaSRepositoryConnectWithAGitConnection(t *testing.T) {
	f := newGitConnFake(t, "table")
	f.repoHook = true
	out := runCaptured(t, newPaaSCmd(), "repository", "connect", "--app", "shop", "--git-connection", "17", "--repo", "acme/shop", "--branch", "main")
	got := f.take()
	if len(got) != 2 || got[0] != "GET /apps/shop" || got[1] != "PUT /apps/shop/services/web/repository map[branch:main git_account_id:17 repo:acme/shop]" {
		t.Errorf("sent %q", got)
	}
	if !strings.Contains(out, "#17 github octo") || !strings.Contains(out, "registered on the repository by Arianet") || strings.Contains(out, "whsec") {
		t.Errorf("output:\n%s", out)
	}

	// Not registered by the service: the manual webhook step is shown.
	f.repoHook = false
	out = runCaptured(t, newPaaSCmd(), "repository", "connect", "--app", "shop", "--url", "https://github.com/acme/shop")
	if got := f.take(); len(got) != 2 || got[1] != "PUT /apps/shop/services/web/repository map[repo_url:https://github.com/acme/shop]" {
		t.Errorf("sent %q", got)
	}
	if !strings.Contains(out, "add a webhook") || !strings.Contains(out, "whsec") {
		t.Errorf("output:\n%s", out)
	}
}

func TestPaaSRepositoryBuild(t *testing.T) {
	f := newGitConnFake(t, "table")
	runCaptured(t, newPaaSCmd(), "repository", "build", "--app", "shop", "--ref", "dev", "--no-wait")
	if got := f.take(); len(got) != 1 || got[0] != "POST /apps/shop/services/web/builds map[ref:dev source:git]" {
		t.Errorf("sent %q", got)
	}
}

func TestPaaSRepositoryRefusals(t *testing.T) {
	f := newGitConnFake(t, "table")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"repository", "connect", "--app", "shop"}, "give --git-connection"},
		{[]string{"repository", "connect", "--app", "shop", "--git-connection", "17"}, "--repo is required"},
		{[]string{"repository", "connect", "--app", "shop", "--git-connection", "17", "--url", "https://github.com/a/b"}, "not both"},
		{[]string{"repository", "connect", "--app", "shop", "--git-connection", "17", "--repo", "a/b", "--token", "x"}, "needs no token"},
		{[]string{"repository", "connect", "--app", "shop", "--url", "http://github.com/a/b"}, "expected https"},
		{[]string{"repository", "connect", "--app", "shop", "--url", "https://u:p@github.com/a/b"}, "without credentials"},
	} {
		if _, err := runErrCaptured(t, newPaaSCmd(), c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
		if got := f.take(); len(got) != 0 {
			t.Errorf("%v: sent %q", c.args, got)
		}
	}
}

func TestBaaSGitConnectWithAGitConnection(t *testing.T) {
	f := newGitConnFake(t, "table")
	out := runCaptured(t, newBaaSCmd(), "git", "connect", "12", "--git-connection", "17", "--repo", "acme/shop", "--no-site")
	got := f.take()
	if len(got) != 2 || got[0] != "GET /git/connections" || got[1] != "PUT /projects/12/git map[git_account_id:17 no_site:true provider:github repo:acme/shop]" {
		t.Errorf("sent %q", got)
	}
	if !strings.Contains(out, "octo") {
		t.Errorf("output:\n%s", out)
	}
	// The connection's provider must match --provider.
	if err := baasRunErr(t, "git", "connect", "12", "--git-connection", "17", "--provider", "gitlab", "--repo", "acme/shop"); err == nil ||
		!strings.Contains(err.Error(), "is a github connection") {
		t.Errorf("err = %v", err)
	}
	f.take()
}

func TestBaaSGitConnectNamesButNeverPicksTheOnlyConnection(t *testing.T) {
	f := newGitConnFake(t, "table")
	// No token and no terminal: refused; the account's one usable GitHub
	// connection is only named (stderr), the PUT is never sent.
	devNull, _ := os.Open(os.DevNull)
	old := os.Stdin
	os.Stdin = devNull
	t.Cleanup(func() { os.Stdin = old; _ = devNull.Close() })
	err := baasRunErr(t, "git", "connect", "12", "--provider", "github", "--repo", "acme/shop")
	if err == nil || !strings.Contains(err.Error(), "the repository token is required") {
		t.Errorf("err = %v", err)
	}
	if got := f.take(); len(got) != 1 || got[0] != "GET /git/connections" {
		t.Errorf("sent %q", got)
	}
}

func TestBaaSGitUpdateSwitchesToAGitConnection(t *testing.T) {
	f := newGitConnFake(t, "table")
	runCaptured(t, newBaaSCmd(), "git", "update", "12", "--git-connection", "17")
	if got := f.take(); len(got) != 1 || got[0] != "PUT /projects/12/git map[git_account_id:17]" {
		t.Errorf("sent %q", got)
	}
}
