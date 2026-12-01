// Package tasks holds the task tools of the Arianet MCP servers: one tool
// for a whole job that takes several API calls (create a BaaS project and
// wait until it is ready, deploy a site, follow a deployment, order a
// server), asked for once and approved once. A server adds them with
// engine.Options.Extra:
//
//	engine.New(cat, caller, engine.Options{Extra: tasks.Tools})
//
// Each task asks for the user's approval with its own plain-language
// summary, at the tier the server gives it (engine.Options.Tiers): a paid
// task is approved in the Arianet panel when the server has panel
// approvals, a destructive one in the conversation.
package tasks

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// PanelURL is the customer panel.
const PanelURL = "https://panel.ariaservice.net"

// Tools are the task tools served by e: the ones whose API operations the
// catalog has.
func Tools(e *engine.Engine) []*engine.Tool {
	all := []*engine.Tool{
		projectBrief(e),
		createBaaSProject(e),
		runBaaSMigrations(e),
		deploySite(e),
		createRepository(e),
		writeFiles(e),
		readCode(e),
		listVersions(e),
		getVersionDiff(e),
		rollbackVersion(e),
		exportCode(e),
		deployStatus(e),
		getLogs(e),
		rollbackSite(e),
		createServer(e),
		serverPower(e),
		runCommand(e),
		serverAgentStatus(e),
	}
	all = append(all, billingTools(e)...)
	out := make([]*engine.Tool, 0, len(all))
	for _, t := range all {
		if t != nil {
			out = append(out, t)
		}
	}
	return out
}

// pollEvery is how often a task reads the state it waits for (tests).
var pollEvery = 3 * time.Second

// HTTPClient uploads site archives to the upload URL the API answers.
var HTTPClient = &http.Client{
	Timeout:       5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// allowPlainHTTP lets tests upload to an http:// test server.
var allowPlainHTTP = false

// scopesOf are the scopes of a catalog operation (nil when the catalog
// does not have it: the task is then not served).
func scopesOf(e *engine.Engine, tool string) ([]string, bool) {
	ct := e.CatalogTool(tool)
	if ct == nil {
		return nil, false
	}
	return append([]string(nil), ct.Scopes...), true
}

// approve asks the user for c at the tier the server gives the task.
func approve(ctx context.Context, e *engine.Engine, c engine.Confirmation, args map[string]any) (bool, string, *engine.ToolResult) {
	c.Tier = e.TierOf(c.Tool)
	return e.Approve(ctx, c, args)
}

// ─── argument helpers ────────────────────────────────────────────────────────

func str(args map[string]any, k string) string {
	switch v := args[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case nil:
		return ""
	default:
		s, _ := engine.ScalarText(v)
		return strings.TrimSpace(s)
	}
}

func boolArg(args map[string]any, k string, def bool) bool {
	if b, ok := args[k].(bool); ok {
		return b
	}
	return def
}

// id is a numeric id argument as a string ("" when missing or not a
// positive number).
func id(args map[string]any, k string) string {
	s := str(args, k)
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

func intArg(args map[string]any, k string) (int64, bool) {
	n, err := strconv.ParseInt(str(args, k), 10, 64)
	return n, err == nil
}

// regionArgs carries the region of a relayed product call.
func regionArgs(args map[string]any, extra map[string]any) map[string]any {
	if r := str(args, "region"); r != "" {
		extra[catalog.ArgRegion] = r
	}
	return extra
}

// ─── answer helpers ──────────────────────────────────────────────────────────

// dig reads a dotted path ("data.upload.url") of a decoded answer.
func dig(v any, path string) any {
	cur := v
	for _, k := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[k]
	}
	return cur
}

func digStr(v any, path string) string {
	s, _ := engine.ScalarText(dig(v, path))
	if s == "<nil>" {
		return ""
	}
	return s
}

func list(v any) []any {
	l, _ := engine.FindList(v)
	return l
}

// failed explains a failed API call of a task.
func failed(e *engine.Engine, what string, err error) *engine.ToolResult {
	var api *engine.APIError
	if errors.As(err, &api) {
		res := e.APIErrorResult(&catalog.Tool{Name: what}, err)
		return res
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return engine.ErrorResult(what + ": stopped (" + err.Error() + ").")
	}
	return engine.ErrorResult(what + " failed: " + err.Error())
}

func apiCode(err error) (int, string) {
	var api *engine.APIError
	if errors.As(err, &api) {
		return api.Status, strings.ToLower(api.Code)
	}
	return 0, ""
}

func schema(props map[string]any, required ...string) []byte {
	return engine.Schema(props, required...)
}

var regionProp = map[string]any{"type": "string", "description": "Regional install, e.g. iran-1 (default: the product's default)."}

var projectProp = map[string]any{"type": "string", "pattern": "^[0-9]+$", "description": "BaaS project id (baas_listProjects)."}

func projectLink(project string) string { return PanelURL + "/baas/projects/" + project }

func toman(n int64) string { return engine.FormatToman(n) }

// faToman is a Toman amount in Persian words for the panel summary.
func faToman(n int64) string {
	if n == 0 {
		return "رایگان"
	}
	return strings.TrimSuffix(engine.FormatToman(n), " Toman") + " تومان"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
