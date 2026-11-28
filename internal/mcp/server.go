// Package mcp is the Model Context Protocol server of the CLI (`arianet
// mcp`): JSON-RPC 2.0 over stdio, serving one tool per operation of every
// Arianet API (generated, see internal/mcp/catalog) plus the high-level
// tools that analyze, plan and deploy a project. It uses the user's API
// token: the token's scopes decide what a model can do, and every call is
// recorded in the account's activity log as that token.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
)

// ProtocolVersions are the MCP revisions this server speaks, newest first.
var ProtocolVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// Caller performs an API request for a product (prefix /baas/v1, /api/v1,
// ...) in a region ("" = the product's default).
type Caller interface {
	Call(ctx context.Context, product catalog.Product, region string, req api.RawRequest) (*api.RawResponse, error)
	// BaseURL is the API host, for showing the exact action.
	BaseURL() string
}

// Options configure a Server.
type Options struct {
	// Products limits the generated tools to these product keys (nil: all).
	Products []string
	// ReadOnly serves only tools that change nothing.
	ReadOnly bool
	// Confirm is "auto" (elicitation when the client supports it, else a
	// confirmation token), "elicitation" or "token".
	Confirm string
	// Tools is "all" (one tool per API operation) or "meta" (search_api,
	// describe_api and call_api in their place, for clients with a small
	// tool budget).
	Tools string
	// Dir is the directory relative paths of the high-level tools resolve
	// against (the project the client was started in).
	Dir string
	// SecretsDir is where answers with secrets are saved (0600) instead of
	// being shown.
	SecretsDir string
	// Version is the CLI's version, reported as serverInfo.version.
	Version string
	// Log receives diagnostics (stderr); nil discards them.
	Log io.Writer
	// Now is the clock (tests).
	Now func() time.Time
	// HTTP performs requests outside the API (a site's upload URL); nil
	// uses a default client.
	HTTP HTTPDoer
}

// Server is one MCP session.
type Server struct {
	opts    Options
	cat     *catalog.Catalog
	caller  Caller
	tools   map[string]*tool
	order   []string
	prods   map[string]catalog.Product
	confirm *confirmStore
	plans   *planStore

	out   io.Writer
	outMu sync.Mutex

	mu          sync.Mutex
	elicitation bool
	initialized bool
	pending     map[string]chan rpcMessage
	cancels     map[string]context.CancelFunc
	nextID      atomic.Int64
	wg          sync.WaitGroup
	// closed is closed when the client's input ends: nothing can answer
	// an elicitation any more.
	closed    chan struct{}
	closeOnce sync.Once
}

// tool is one served tool.
type tool struct {
	name        string
	title       string
	description string
	schema      json.RawMessage
	class       string
	destructive bool
	gen         *catalog.Tool // generated: the API operation
	run         func(s *Server, ctx context.Context, args map[string]any) *ToolResult
}

// New builds a server over the catalog.
func New(cat *catalog.Catalog, caller Caller, opts Options) (*Server, error) {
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
	s := &Server{
		opts:    opts,
		cat:     cat,
		caller:  caller,
		tools:   map[string]*tool{},
		prods:   map[string]catalog.Product{},
		confirm: newConfirmStore(opts.Now),
		plans:   newPlanStore(),
		pending: map[string]chan rpcMessage{},
		cancels: map[string]context.CancelFunc{},
		closed:  make(chan struct{}),
	}
	for _, p := range cat.Products {
		s.prods[p.Key] = p
	}
	want := map[string]bool{}
	for _, p := range opts.Products {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, ok := s.prods[p]; !ok {
			keys := make([]string, 0, len(s.prods))
			for k := range s.prods {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return nil, fmt.Errorf("unknown product %q (one of %s)", p, strings.Join(keys, ", "))
		}
		want[p] = true
	}
	for _, t := range s.appTools() {
		s.add(t)
	}
	if opts.Tools == "meta" {
		for _, t := range s.metaTools() {
			s.add(t)
		}
	} else {
		s.add(s.searchTool())
		for i := range cat.Tools {
			ct := &cat.Tools[i]
			if len(want) > 0 && !want[ct.Product] {
				continue
			}
			s.add(generatedTool(ct))
		}
	}
	return s, nil
}

func (s *Server) add(t *tool) {
	if t == nil {
		return
	}
	if s.opts.ReadOnly && t.class != catalog.ClassRead {
		return
	}
	if _, dup := s.tools[t.name]; dup {
		return
	}
	s.tools[t.name] = t
	s.order = append(s.order, t.name)
}

// ─── JSON-RPC ────────────────────────────────────────────────────────────────

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

const (
	errParse          = -32700
	errInvalidRequest = -32600
	errMethodNotFound = -32601
	errInvalidParams  = -32602
	errInternal       = -32603
)

// maxMessageBytes bounds one incoming message.
const maxMessageBytes = 32 << 20

// Serve reads newline-delimited JSON-RPC messages from in and answers on
// out until in ends or ctx is cancelled.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	s.out = out
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := bufio.NewReaderSize(in, 1<<16)
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		defer close(lines)
		for {
			line, err := readLine(r)
			if len(line) > 0 {
				select {
				case lines <- line:
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return ctx.Err()
		case line, ok := <-lines:
			if !ok {
				// Let calls in flight answer before the session ends; none
				// of them can be confirmed any more.
				s.closeOnce.Do(func() { close(s.closed) })
				s.wg.Wait()
				select {
				case err := <-readErr:
					if errors.Is(err, io.EOF) {
						return nil
					}
					return err
				default:
					return nil
				}
			}
			s.handle(ctx, line)
		}
	}
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var buf []byte
	for {
		chunk, isPrefix, err := r.ReadLine()
		buf = append(buf, chunk...)
		if len(buf) > maxMessageBytes {
			// Drop the rest of an oversized line.
			for isPrefix && err == nil {
				_, isPrefix, err = r.ReadLine()
			}
			return []byte("{}"), err
		}
		if err != nil || !isPrefix {
			return trimSpace(buf), err
		}
	}
}

func trimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func (s *Server) handle(ctx context.Context, line []byte) {
	if len(line) == 0 {
		return
	}
	if line[0] == '[' {
		// Batches (2025-03-26) are answered message by message.
		var batch []json.RawMessage
		if err := json.Unmarshal(line, &batch); err != nil {
			s.send(rpcMessage{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: errParse, Message: "parse error"}})
			return
		}
		for _, m := range batch {
			s.handle(ctx, m)
		}
		return
	}
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		s.send(rpcMessage{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: errParse, Message: "parse error"}})
		return
	}
	switch {
	case msg.Method == "" && len(msg.ID) > 0:
		// An answer to one of our requests (elicitation).
		s.mu.Lock()
		ch := s.pending[string(msg.ID)]
		delete(s.pending, string(msg.ID))
		s.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	case len(msg.ID) == 0:
		s.notification(msg)
	default:
		s.request(ctx, msg)
	}
}

func (s *Server) notification(msg rpcMessage) {
	switch msg.Method {
	case "notifications/initialized":
		s.mu.Lock()
		s.initialized = true
		s.mu.Unlock()
	case "notifications/cancelled":
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if json.Unmarshal(msg.Params, &p) == nil {
			s.mu.Lock()
			if cancel := s.cancels[string(p.RequestID)]; cancel != nil {
				cancel()
			}
			s.mu.Unlock()
		}
	}
}

func (s *Server) request(ctx context.Context, msg rpcMessage) {
	switch msg.Method {
	case "initialize":
		s.reply(msg.ID, s.initialize(msg.Params), nil)
	case "ping":
		s.reply(msg.ID, map[string]any{}, nil)
	case "tools/list":
		s.reply(msg.ID, s.listTools(), nil)
	case "tools/call":
		callCtx, cancel := context.WithCancel(ctx)
		s.mu.Lock()
		s.cancels[string(msg.ID)] = cancel
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				cancel()
				s.mu.Lock()
				delete(s.cancels, string(msg.ID))
				s.mu.Unlock()
			}()
			res, rerr := s.callTool(callCtx, msg.Params)
			if callCtx.Err() != nil && ctx.Err() == nil {
				// Cancelled by the client: no answer is expected.
				return
			}
			s.reply(msg.ID, res, rerr)
		}()
	case "resources/list":
		s.reply(msg.ID, map[string]any{"resources": []any{}}, nil)
	case "resources/templates/list":
		s.reply(msg.ID, map[string]any{"resourceTemplates": []any{}}, nil)
	case "prompts/list":
		s.reply(msg.ID, map[string]any{"prompts": []any{}}, nil)
	default:
		s.reply(msg.ID, nil, &rpcError{Code: errMethodNotFound, Message: "method not found: " + msg.Method})
	}
}

func (s *Server) reply(id json.RawMessage, result any, rerr *rpcError) {
	m := rpcMessage{JSONRPC: "2.0", ID: id}
	if rerr != nil {
		m.Error = rerr
	} else {
		b, err := json.Marshal(result)
		if err != nil {
			m.Error = &rpcError{Code: errInternal, Message: err.Error()}
		} else {
			m.Result = b
		}
	}
	s.send(m)
}

func (s *Server) send(m rpcMessage) {
	b, err := json.Marshal(m)
	if err != nil {
		fmt.Fprintln(s.opts.Log, "mcp: encode:", err)
		return
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	_, _ = s.out.Write(append(b, '\n'))
}

// ask sends a request to the client and waits for its answer.
func (s *Server) ask(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := fmt.Sprintf("\"arianet-%d\"", s.nextID.Add(1))
	ch := make(chan rpcMessage, 1)
	s.mu.Lock()
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	b, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	s.send(rpcMessage{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method, Params: b})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closed:
		return nil, errors.New("the client closed the session")
	case m := <-ch:
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	}
}

// ─── initialize / tools ──────────────────────────────────────────────────────

func (s *Server) initialize(params json.RawMessage) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Elicitation json.RawMessage `json:"elicitation"`
		} `json:"capabilities"`
	}
	_ = json.Unmarshal(params, &p)
	version := ProtocolVersions[0]
	for _, v := range ProtocolVersions {
		if v == p.ProtocolVersion {
			version = v
		}
	}
	s.mu.Lock()
	s.elicitation = len(p.Capabilities.Elicitation) > 0 && string(p.Capabilities.Elicitation) != "null"
	s.mu.Unlock()
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": "arianet", "title": "Arianet", "version": s.opts.Version},
		"instructions":    instructions,
	}
}

const instructions = `Arianet MCP server: every Arianet API operation (VPS, Cloud, bare metal, hosting, SMS, BaaS, wallet, invoices, SSH keys, firewalls, API tokens) is a tool named <product>_<operationId>, plus analyze, plan, deploy, status, logs, rollback and connect-git for whole apps.
Safety rules, enforced by the server:
- Read tools run at once.
- Tools that change, delete or cost money run only after the user confirms. When the client supports elicitation the user is asked directly. Otherwise the first call answers "confirmation required" with the exact action (and, for paid actions, the price) and a confirm_token: show that text to the user word for word, wait for their explicit yes, then call the same tool with the same arguments plus confirm_token. Never send a token the user did not approve; a changed argument needs a new confirmation.
- Secrets in answers are redacted; reveal endpoints show them only with reveal=true when the user asked, after confirmation. Secrets a create returns are saved to a private local file whose path is given instead.
- The API token's scopes decide what is allowed; every call is in the account's activity log.
For an app: analyze the directory, then plan (creates nothing, shows monthly prices), show the plan to the user, then deploy it step by step.`

func (s *Server) listTools() map[string]any {
	list := make([]map[string]any, 0, len(s.order))
	for _, name := range s.order {
		t := s.tools[name]
		// Hints only where they differ from the defaults (MCP assumes a
		// tool may be destructive unless told otherwise).
		ann := map[string]any{}
		switch {
		case t.class == catalog.ClassRead:
			ann["readOnlyHint"] = true
		case t.class == catalog.ClassDestructive || t.destructive:
			ann["destructiveHint"] = true
		default:
			ann["destructiveHint"] = false
		}
		if t.gen == nil {
			ann["openWorldHint"] = false
		} else if t.gen.Method == "PUT" || t.gen.Method == "DELETE" {
			ann["idempotentHint"] = true
		}
		entry := map[string]any{
			"name":        t.name,
			"description": t.description,
			"inputSchema": t.schema,
			"annotations": ann,
		}
		if t.title != "" {
			entry["title"] = t.title
		}
		list = append(list, entry)
	}
	return map[string]any{"tools": list}
}

// ToolResult is a tools/call result.
type ToolResult struct {
	Content           []map[string]any `json:"content"`
	StructuredContent any              `json:"structuredContent,omitempty"`
	IsError           bool             `json:"isError,omitempty"`
}

func textResult(text string) *ToolResult {
	return &ToolResult{Content: []map[string]any{{"type": "text", "text": text}}}
}

func errorResult(text string) *ToolResult {
	r := textResult(text)
	r.IsError = true
	return r
}

func (s *Server) callTool(ctx context.Context, params json.RawMessage) (res *ToolResult, rerr *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: errInvalidParams, Message: "invalid params"}
	}
	t, ok := s.tools[p.Name]
	if !ok {
		return nil, &rpcError{Code: errInvalidParams, Message: "unknown tool: " + p.Name}
	}
	args := map[string]any{}
	if len(p.Arguments) > 0 && string(p.Arguments) != "null" {
		dec := json.NewDecoder(strings.NewReader(string(p.Arguments)))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return errorResult("arguments must be a JSON object: " + err.Error()), nil
		}
	}
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintln(s.opts.Log, "mcp: tool panic:", p.Name, r)
			res, rerr = errorResult(fmt.Sprintf("internal error in %s", p.Name)), nil
		}
	}()
	return t.run(s, ctx, args), nil
}

func (s *Server) supportsElicitation() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.elicitation
}
