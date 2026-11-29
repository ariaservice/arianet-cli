// Package engine is the transport-independent core of the Arianet MCP
// servers: the tools generated from the API catalog (one per operation, or
// search_api / describe_api / call_api in their place), how a call becomes
// an API request, the user's confirmation of changes and paid actions, the
// pricing of billable calls, and the redaction and size limits of answers.
//
// A transport (the CLI's stdio server, a remote HTTP server) frames
// JSON-RPC and hands each request to Engine.Handle; what the engine needs
// from its surroundings comes through interfaces: Caller sends the API
// requests, ConfirmStore keeps confirmation tokens, Files reaches the
// user's files (nil for a remote server), ToolFilter narrows the tools to
// what a connection may use, and Session (per request, WithSession) lets
// the engine ask the user through the client.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// ProtocolVersions are the MCP revisions the engine speaks, newest first.
var ProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// NegotiateVersion is the revision answered to a client asking for v: v
// when the engine speaks it, else the newest.
func NegotiateVersion(v string) string {
	for _, pv := range ProtocolVersions {
		if pv == v {
			return v
		}
	}
	return ProtocolVersions[0]
}

// Options configure an Engine.
type Options struct {
	// Products limits the generated tools to these product keys (nil: all).
	// An unknown key is an error.
	Products []string
	// ReadOnly serves only tools that change nothing.
	ReadOnly bool
	// Filter narrows the tools further (granted scopes, products, classes);
	// nil serves every tool.
	Filter ToolFilter
	// Confirm is "auto" (elicitation when the client supports it, else a
	// confirmation token), "elicitation" or "token".
	Confirm string
	// Tools is "all" (one tool per API operation) or "meta" (search_api,
	// describe_api and call_api in their place, for clients with a small
	// tool budget).
	Tools string
	// SplitCallAPI serves call_api_read (reads only, read-only) and
	// call_api_write (changes) in place of call_api in the "meta" tool set,
	// so no single tool both reads and writes (directory review rules).
	SplitCallAPI bool
	// ExplicitAnnotations gives every tool all four hints (readOnlyHint,
	// destructiveHint, idempotentHint, openWorldHint) instead of only those
	// that differ from the protocol's defaults.
	ExplicitAnnotations bool
	// Files reaches the user's files; nil removes body_file and save_to and
	// keeps secrets shown once out of answers (see SecretsHint).
	Files Files
	// ConfirmStore keeps confirmation tokens; nil keeps them in memory.
	ConfirmStore ConfirmStore
	// Tiers decides how each tool that is not a read is approved (nil:
	// every one is confirmed, the CLI's rule).
	Tiers TierFunc
	// Panel files the out-of-band approvals of TierPanel tools (nil: such
	// tools are refused).
	Panel PanelApprovals
	// Resources and Prompts are served by resources/list, resources/read,
	// prompts/list and prompts/get (guides for the model).
	Resources []Resource
	Prompts   []Prompt
	// Extra returns tools served before the generated ones (the CLI's
	// directory tools, a remote server's task tools). Filter and ReadOnly
	// apply to them too.
	Extra func(*Engine) []*Tool

	// Name, Title and Version are the serverInfo of initialize; Name
	// defaults to "arianet", Title to "Arianet".
	Name, Title, Version string
	// Instructions are initialize's instructions (default:
	// DefaultInstructions).
	Instructions string
	// Agent names the channel in every Request (default "mcp").
	Agent string
	// ScopeHint follows a refusal for a missing scope (default: how to make
	// an API token with it).
	ScopeHint string
	// AuthHint follows a refusal for a missing or invalid token.
	AuthHint string
	// SecretsHint is the note of an answer whose secrets were redacted and
	// could not be saved for the user (Files nil).
	SecretsHint string
	// ApproveDescription describes the approve field of an elicitation.
	ApproveDescription string

	// Log receives diagnostics; nil discards them.
	Log io.Writer
	// Now is the clock (tests).
	Now func() time.Time
}

// DefaultInstructions describe the generated tools and their safety rules.
const DefaultInstructions = `Arianet MCP server: every Arianet API operation (VPS, Cloud, bare metal, hosting, SMS, BaaS, wallet, invoices, SSH keys, firewalls) is a tool named <product>_<operationId>, or is reached with search_api, describe_api and call_api.
Safety rules, enforced by the server:
- Read tools run at once.
- Tools that change, delete or cost money run only after the user confirms. When the client supports elicitation the user is asked directly. Otherwise the first call answers "confirmation required" with the exact action (and, for paid actions, the price) and a confirm_token: show that text to the user word for word, wait for their explicit yes, then call the same tool with the same arguments plus confirm_token. Never send a token the user did not approve; a changed argument needs a new confirmation.
- Secrets in answers are redacted; the user sees them in the Arianet panel.
- The connection's scopes decide what is allowed; every call is in the account's activity log.`

// Tool is one served tool.
type Tool struct {
	Name        string
	Title       string
	Description string
	Schema      json.RawMessage
	// Class is the safety class (catalog.ClassRead, ...).
	Class       string
	Destructive bool
	// Product and Scopes are what a ToolFilter checks: the product key and
	// the token scopes of which any one allows the tool (empty: none).
	Product string
	Scopes  []string
	// Gen is the API operation of a generated tool (nil for the others).
	Gen *catalog.Tool
	Run func(ctx context.Context, args map[string]any) *ToolResult
}

// Engine serves the tools of one configuration. It holds no per-client
// state and is safe for concurrent use: a remote server builds one per
// connection's options (or caches them by options), the CLI one per
// session.
type Engine struct {
	opts    Options
	cat     *catalog.Catalog
	caller  Caller
	tools   map[string]*Tool
	order   []string
	prods   map[string]catalog.Product
	confirm ConfirmStore
}

// New builds an engine over the catalog.
func New(cat *catalog.Catalog, caller Caller, opts Options) (*Engine, error) {
	if opts.Confirm == "" {
		opts.Confirm = "auto"
	}
	if opts.Tools == "" {
		opts.Tools = "all"
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	if opts.Name == "" {
		opts.Name = "arianet"
	}
	if opts.Title == "" {
		opts.Title = "Arianet"
	}
	if opts.Instructions == "" {
		opts.Instructions = DefaultInstructions
	}
	if opts.Agent == "" {
		opts.Agent = "mcp"
	}
	if opts.ScopeHint == "" {
		opts.ScopeHint = "Create one at https://cloud.ariaservice.net/users/api-tokens"
	}
	if opts.AuthHint == "" {
		opts.AuthHint = "The API token is missing or invalid: run `arianet configure` (or set ARIANET_TOKEN) and restart the MCP server."
	}
	if opts.SecretsHint == "" {
		opts.SecretsHint = "The answer holds secrets shown only once; they are redacted here. The user sees them in the Arianet panel (https://cloud.ariaservice.net)."
	}
	if opts.ApproveDescription == "" {
		opts.ApproveDescription = "Yes runs exactly the action above with your API token."
	}
	switch opts.Confirm {
	case "auto", "elicitation", "token":
	default:
		return nil, fmt.Errorf("unknown confirmation mode %q (auto, elicitation or token)", opts.Confirm)
	}
	switch opts.Tools {
	case "all", "meta":
	default:
		return nil, fmt.Errorf("unknown tool set %q (all or meta)", opts.Tools)
	}
	e := &Engine{
		opts:    opts,
		cat:     cat,
		caller:  caller,
		tools:   map[string]*Tool{},
		prods:   map[string]catalog.Product{},
		confirm: opts.ConfirmStore,
	}
	if e.confirm == nil {
		e.confirm = NewMemoryConfirmStore(opts.Now)
	}
	for _, p := range cat.Products {
		e.prods[p.Key] = p
	}
	want := map[string]bool{}
	for _, p := range opts.Products {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := e.prods[p]; !ok {
			keys := make([]string, 0, len(e.prods))
			for k := range e.prods {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return nil, fmt.Errorf("unknown product %q (one of %s)", p, strings.Join(keys, ", "))
		}
		want[p] = true
	}
	if opts.Extra != nil {
		for _, t := range opts.Extra(e) {
			e.add(t)
		}
	}
	if opts.Tools == "meta" {
		for _, t := range e.metaTools() {
			e.add(t)
		}
	} else {
		e.add(e.searchTool())
		for i := range cat.Tools {
			ct := &cat.Tools[i]
			if len(want) > 0 && !want[ct.Product] {
				continue
			}
			e.add(e.generatedTool(ct))
		}
	}
	return e, nil
}

// allowed reports whether the options let the session use t.
func (e *Engine) allowed(t *Tool) bool {
	if e.opts.ReadOnly && t.Class != catalog.ClassRead {
		return false
	}
	return e.opts.Filter == nil || e.opts.Filter.Allow(t)
}

func (e *Engine) add(t *Tool) {
	if t == nil || !e.allowed(t) {
		return
	}
	if _, dup := e.tools[t.Name]; dup {
		return
	}
	e.tools[t.Name] = t
	e.order = append(e.order, t.Name)
}

// Options are the engine's options, defaults filled in.
func (e *Engine) Options() Options { return e.opts }

// Catalog is the catalog the engine serves.
func (e *Engine) Catalog() *catalog.Catalog { return e.cat }

// Caller is the engine's caller.
func (e *Engine) Caller() Caller { return e.caller }

// Product is the catalog product of a key.
func (e *Engine) Product(key string) (catalog.Product, bool) {
	p, ok := e.prods[key]
	return p, ok
}

// Tool is the served tool of a name (nil when it is not served).
func (e *Engine) Tool(name string) *Tool { return e.tools[name] }

// ToolNames are the served tools, in tools/list order.
func (e *Engine) ToolNames() []string { return append([]string(nil), e.order...) }

// ─── Session ─────────────────────────────────────────────────────────────────

// Session is the client of one request, for the requests the engine sends
// it (elicitation). A transport without a way back to the client passes
// none: changes are then confirmed with a confirmation token.
type Session interface {
	// SupportsElicitation reports whether the client declared the
	// elicitation capability.
	SupportsElicitation() bool
	// Request sends a request to the client and waits for its result.
	Request(ctx context.Context, method string, params any) (json.RawMessage, error)
}

type sessionKey struct{}

// WithSession attaches the client's session to a request's context.
func WithSession(ctx context.Context, s Session) context.Context {
	return context.WithValue(ctx, sessionKey{}, s)
}

func sessionFrom(ctx context.Context) Session {
	s, _ := ctx.Value(sessionKey{}).(Session)
	return s
}

// ─── JSON-RPC methods ────────────────────────────────────────────────────────

// RPCError is a JSON-RPC error.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// JSON-RPC error codes.
const (
	ErrParse          = -32700
	ErrInvalidRequest = -32600
	ErrMethodNotFound = -32601
	ErrInvalidParams  = -32602
	ErrInternal       = -32603
)

// Handle answers one request: initialize, ping, tools/list, tools/call and
// the empty resources and prompts lists. The result is JSON-encodable;
// tools/call may take long (it may wait for the user's confirmation) and
// honours ctx.
func (e *Engine) Handle(ctx context.Context, method string, params json.RawMessage) (any, *RPCError) {
	switch method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(params, &p)
		return e.Initialize(p.ProtocolVersion), nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return e.ListTools(), nil
	case "tools/call":
		return e.CallTool(ctx, params)
	case "resources/list":
		return e.listResources(), nil
	case "resources/read":
		return e.readResource(params)
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{}}, nil
	case "prompts/list":
		return e.listPrompts(), nil
	case "prompts/get":
		return e.getPrompt(params)
	}
	return nil, &RPCError{Code: ErrMethodNotFound, Message: "method not found: " + method}
}

// Initialize is the result of initialize for a client asking for
// protocolVersion.
func (e *Engine) Initialize(protocolVersion string) map[string]any {
	info := map[string]any{"name": e.opts.Name, "title": e.opts.Title, "version": e.opts.Version}
	return map[string]any{
		"protocolVersion": NegotiateVersion(protocolVersion),
		"capabilities":    e.capabilities(),
		"serverInfo":      info,
		"instructions":    e.opts.Instructions,
	}
}

// ListTools is the result of tools/list.
func (e *Engine) ListTools() map[string]any {
	list := make([]map[string]any, 0, len(e.order))
	for _, name := range e.order {
		t := e.tools[name]
		schema := t.Schema
		if e.tier(t) == TierPanel {
			schema = withProp(schema, catalog.ArgApprovalID, map[string]any{"type": "string",
				"description": "Only after the user approved this exact action in the Arianet panel: the approval_id the first answer gave."})
		}
		entry := map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"inputSchema": schema,
			"annotations": e.Annotations(t),
		}
		if t.Title != "" {
			entry["title"] = t.Title
		}
		list = append(list, entry)
	}
	return map[string]any{"tools": list}
}

// Annotations are a tool's hints. Without ExplicitAnnotations only those
// that differ from the protocol's defaults are set (MCP assumes a tool may
// be destructive unless told otherwise).
func (e *Engine) Annotations(t *Tool) map[string]any {
	read := t.Class == catalog.ClassRead
	destructive := !read && (t.Class == catalog.ClassDestructive || t.Destructive)
	idempotent := t.Gen != nil && (t.Gen.Method == "PUT" || t.Gen.Method == "DELETE")
	if e.opts.ExplicitAnnotations {
		return map[string]any{
			"readOnlyHint":    read,
			"destructiveHint": destructive,
			"idempotentHint":  read || idempotent,
			"openWorldHint":   t.Gen != nil,
		}
	}
	ann := map[string]any{}
	switch {
	case read:
		ann["readOnlyHint"] = true
	case destructive:
		ann["destructiveHint"] = true
	default:
		ann["destructiveHint"] = false
	}
	if t.Gen == nil {
		ann["openWorldHint"] = false
	} else if idempotent {
		ann["idempotentHint"] = true
	}
	return ann
}

// CallTool runs a tools/call request. A tool's own failure is a result
// with isError; an unknown tool or unreadable params is an RPCError.
func (e *Engine) CallTool(ctx context.Context, params json.RawMessage) (res *ToolResult, rerr *RPCError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &RPCError{Code: ErrInvalidParams, Message: "invalid params"}
	}
	t, ok := e.tools[p.Name]
	if !ok {
		return nil, &RPCError{Code: ErrInvalidParams, Message: "unknown tool: " + p.Name}
	}
	args := map[string]any{}
	if len(p.Arguments) > 0 && string(p.Arguments) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(p.Arguments)))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return ErrorResult("arguments must be a JSON object: " + err.Error()), nil
		}
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintln(e.opts.Log, "mcp: tool panic:", p.Name, r)
			res, rerr = ErrorResult(fmt.Sprintf("internal error in %s", p.Name)), nil
		}
	}()
	return t.Run(ctx, args), nil
}
