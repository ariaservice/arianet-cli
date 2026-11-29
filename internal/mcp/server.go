// Package mcp is the Model Context Protocol server of the CLI (`arianet
// mcp`): JSON-RPC 2.0 over stdio around the transport-independent engine
// (pkg/mcp/engine: one tool per operation of every Arianet API, generated
// from pkg/mcp/catalog), plus the high-level tools that analyze, plan and
// deploy a project in a local directory. It uses the user's API token: the
// token's scopes decide what a model can do, and every call is recorded in
// the account's activity log as that token.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// ProtocolVersions are the MCP revisions this server speaks, newest first.
var ProtocolVersions = engine.ProtocolVersions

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

// Server is one MCP session over stdio.
type Server struct {
	opts   Options
	eng    *engine.Engine
	cat    *catalog.Catalog
	caller Caller
	files  *localFiles
	plans  *planStore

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

// ToolResult is a tools/call result.
type ToolResult = engine.ToolResult

// New builds a server over the catalog.
func New(cat *catalog.Catalog, caller Caller, opts Options) (*Server, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	s := &Server{
		opts:    opts,
		cat:     cat,
		caller:  caller,
		files:   &localFiles{dir: opts.Dir, secretsDir: opts.SecretsDir, now: opts.Now},
		plans:   newPlanStore(),
		pending: map[string]chan rpcMessage{},
		cancels: map[string]context.CancelFunc{},
		closed:  make(chan struct{}),
	}
	eng, err := engine.New(cat, engineCaller{caller}, s.engineOptions())
	if err != nil {
		return nil, err
	}
	s.eng = eng
	return s, nil
}

// engineOptions are the engine's options of the CLI: local files, the
// directory tools first, the CLI's instructions.
func (s *Server) engineOptions() engine.Options {
	return engine.Options{
		Products:     s.opts.Products,
		ReadOnly:     s.opts.ReadOnly,
		Confirm:      s.opts.Confirm,
		Tools:        s.opts.Tools,
		Files:        s.files,
		Extra:        func(*engine.Engine) []*engine.Tool { return s.appTools() },
		Version:      s.opts.Version,
		Instructions: instructions,
		Log:          s.opts.Log,
		Now:          s.opts.Now,
	}
}

// engineCaller adapts the CLI's API client to the engine.
type engineCaller struct{ c Caller }

func (ec engineCaller) Call(ctx context.Context, p catalog.Product, region string, r engine.Request) (*engine.Response, error) {
	resp, err := ec.c.Call(ctx, p, region, api.RawRequest{
		Method: r.Method, Path: r.Path, Query: r.Query, Body: r.Body, BodySize: r.BodySize,
		ContentType: r.ContentType, Headers: r.Headers, StreamFor: r.StreamFor, Agent: r.Agent,
	})
	if err != nil {
		return nil, engineError(err)
	}
	return &engine.Response{Status: resp.Status, ContentType: resp.ContentType, Body: resp.Body, Truncated: resp.Truncated, Headers: resp.Headers}, nil
}

func (ec engineCaller) BaseURL() string { return ec.c.BaseURL() }

// engineError turns the client's API refusal into the engine's.
func engineError(err error) error {
	var apiErr *api.APIError
	if errors.As(err, &apiErr) {
		return &engine.APIError{Status: apiErr.Status, Code: apiErr.Code, Message: apiErr.Message, Reason: apiErr.Reason, RetryAfter: apiErr.RetryAfter, Body: apiErr.Body}
	}
	return err
}

// ─── JSON-RPC ────────────────────────────────────────────────────────────────

type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *engine.RPCError `json:"error,omitempty"`
}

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
			s.send(rpcMessage{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &engine.RPCError{Code: engine.ErrParse, Message: "parse error"}})
			return
		}
		for _, m := range batch {
			s.handle(ctx, m)
		}
		return
	}
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		s.send(rpcMessage{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &engine.RPCError{Code: engine.ErrParse, Message: "parse error"}})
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
		var p struct {
			Capabilities struct {
				Elicitation json.RawMessage `json:"elicitation"`
			} `json:"capabilities"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		s.mu.Lock()
		s.elicitation = len(p.Capabilities.Elicitation) > 0 && string(p.Capabilities.Elicitation) != "null"
		s.mu.Unlock()
		res, rerr := s.eng.Handle(ctx, msg.Method, msg.Params)
		s.reply(msg.ID, res, rerr)
	case "tools/call":
		callCtx, cancel := context.WithCancel(engine.WithSession(ctx, s))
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
			res, rerr := s.eng.CallTool(callCtx, msg.Params)
			if callCtx.Err() != nil && ctx.Err() == nil {
				// Cancelled by the client: no answer is expected.
				return
			}
			s.reply(msg.ID, res, rerr)
		}()
	default:
		res, rerr := s.eng.Handle(ctx, msg.Method, msg.Params)
		s.reply(msg.ID, res, rerr)
	}
}

func (s *Server) reply(id json.RawMessage, result any, rerr *engine.RPCError) {
	m := rpcMessage{JSONRPC: "2.0", ID: id}
	if rerr != nil {
		m.Error = rerr
	} else {
		b, err := json.Marshal(result)
		if err != nil {
			m.Error = &engine.RPCError{Code: engine.ErrInternal, Message: err.Error()}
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

// Request sends a request to the client and waits for its answer
// (engine.Session).
func (s *Server) Request(ctx context.Context, method string, params any) (json.RawMessage, error) {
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

// SupportsElicitation reports whether the client declared elicitation
// (engine.Session).
func (s *Server) SupportsElicitation() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.elicitation
}

const instructions = `Arianet MCP server: every Arianet API operation (VPS, Cloud, bare metal, hosting, SMS, BaaS, wallet, invoices, SSH keys, firewalls, API tokens) is a tool named <product>_<operationId>, plus analyze, plan, deploy, status, logs, rollback and connect-git for whole apps.
Safety rules, enforced by the server:
- Read tools run at once.
- Tools that change, delete or cost money run only after the user confirms. When the client supports elicitation the user is asked directly. Otherwise the first call answers "confirmation required" with the exact action (and, for paid actions, the price) and a confirm_token: show that text to the user word for word, wait for their explicit yes, then call the same tool with the same arguments plus confirm_token. Never send a token the user did not approve; a changed argument needs a new confirmation.
- Secrets in answers are redacted; reveal endpoints show them only with reveal=true when the user asked, after confirmation. Secrets a create returns are saved to a private local file whose path is given instead.
- The API token's scopes decide what is allowed; every call is in the account's activity log.
For an app: analyze the directory, then plan (creates nothing, shows monthly prices), show the plan to the user, then deploy it step by step.`
