package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// Schema is an object input schema of these properties.
func Schema(props map[string]any, required ...string) json.RawMessage {
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	b, _ := json.Marshal(s)
	return b
}

// ToolByOperation is the catalog entry of a product's operation.
func (e *Engine) ToolByOperation(product, opID string) *catalog.Tool {
	for i := range e.cat.Tools {
		if e.cat.Tools[i].Product == product && e.cat.Tools[i].OperationID == opID {
			return &e.cat.Tools[i]
		}
	}
	return nil
}

// Direct calls a product API without a catalog entry and decodes the
// JSON answer (nil when it is not JSON). A refusal is an *APIError.
func (e *Engine) Direct(ctx context.Context, product, region, method, path string, query url.Values, body any) (any, error) {
	prod, ok := e.prods[product]
	if !ok {
		return nil, fmt.Errorf("unknown product %s", product)
	}
	req := Request{Method: method, Path: path, Query: query, Agent: e.opts.Agent, Headers: map[string]string{}}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req.Body = bytes.NewReader(b)
		req.BodySize = int64(len(b))
		req.ContentType = "application/json"
	}
	resp, err := e.caller.Call(ctx, prod, region, req)
	if err != nil {
		return nil, err
	}
	v, _ := DecodeJSON(resp.Body)
	return v, nil
}

// catalogAllowed reports whether the options let the session reach a
// catalog operation through the meta tools.
func (e *Engine) catalogAllowed(ct *catalog.Tool) bool {
	t := e.generatedTool(ct)
	return t != nil && e.allowed(t)
}

func (e *Engine) searchTool() *Tool {
	return &Tool{
		Name:  "search_api",
		Title: "Find Arianet API tools",
		Description: "Search the Arianet API tools (every operation of every product) by words, e.g. \"create server\", \"baas keys\", " +
			"\"invoice\". Answers each match's tool name, product, safety class and the token scope it needs.",
		Schema: Schema(map[string]any{
			"query":   map[string]any{"type": "string"},
			"product": map[string]any{"type": "string", "description": "Only this product: " + strings.Join(e.productKeys(), ", ")},
			"class":   map[string]any{"type": "string", "enum": []string{"read", "write", "destructive", "billable"}},
			"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 100, "description": "Default 20."},
		}, "query"),
		Class: catalog.ClassRead,
		Run:   e.runSearch,
	}
}

func (e *Engine) productKeys() []string {
	keys := make([]string, 0, len(e.cat.Products))
	for _, p := range e.cat.Products {
		keys = append(keys, p.Key)
	}
	return keys
}

func (e *Engine) runSearch(ctx context.Context, args map[string]any) *ToolResult {
	q, _ := args["query"].(string)
	product, _ := args["product"].(string)
	class, _ := args["class"].(string)
	limit := 20
	if n, ok := AsInt(args["limit"]); ok && n > 0 {
		limit = min(n, 100)
	}
	words := strings.Fields(strings.ToLower(q))
	type hit struct {
		score int
		t     *catalog.Tool
	}
	var hits []hit
	for i := range e.cat.Tools {
		t := &e.cat.Tools[i]
		if (product != "" && t.Product != product) || (class != "" && t.Class != class) {
			continue
		}
		if !e.catalogAllowed(t) {
			continue
		}
		name := strings.ToLower(t.Name + " " + strings.ReplaceAll(t.Path, "/", " ") + " " + splitWords(t.OperationID))
		text := strings.ToLower(t.Title + " " + t.Description)
		score := 0
		for _, w := range words {
			switch {
			case strings.Contains(name, w):
				score += 3
			case strings.Contains(text, w):
				score++
			}
		}
		if score > 0 || len(words) == 0 {
			hits = append(hits, hit{score, t})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		out = append(out, map[string]any{
			"tool": h.t.Name, "title": h.t.Title, "class": h.t.Class, "api": h.t.Method + " " + e.prods[h.t.Product].Prefix + h.t.Path,
			"scopes": h.t.Scopes, "served": e.tools[h.t.Name] != nil,
		})
	}
	note := ""
	if e.opts.Tools == "meta" {
		note = "Call describe_api for a tool's arguments, then call_api to run it."
		if e.opts.SplitCallAPI {
			note = "Call describe_api for a tool's arguments, then call_api_read (class read) or call_api_write (the others) to run it."
		}
	} else if len(e.opts.Products) > 0 {
		note = "Tools with served=false are not loaded in this session (--products); restart the server with their product to call them."
	}
	return JSONResult(map[string]any{"matches": out}, note)
}

func splitWords(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// unavailable explains why a catalog operation is out of this session's
// reach, or is "" when it is in reach.
func (e *Engine) unavailable(t *catalog.Tool) string {
	if e.opts.ReadOnly && t.Class != catalog.ClassRead {
		return t.Name + " changes state; this server runs read-only."
	}
	if !e.catalogAllowed(t) {
		return t.Name + " is not available with this connection (its scopes or its safety class are not granted)."
	}
	return ""
}

func (e *Engine) metaTools() []*Tool {
	// call_api is as safe as the most dangerous operation it reaches.
	callClass := catalog.ClassRead
	for i := range e.cat.Tools {
		if ct := &e.cat.Tools[i]; ct.Class != catalog.ClassRead && e.catalogAllowed(ct) {
			callClass = catalog.ClassBillable
			break
		}
	}
	callSchema := Schema(map[string]any{
		"tool":          map[string]any{"type": "string"},
		"arguments":     map[string]any{"type": "object"},
		"confirm_token": map[string]any{"type": "string", "description": "Only after the user approved the exact action the last answer showed: its token."},
	}, "tool")
	if e.opts.Panel != nil {
		callSchema = withProp(callSchema, catalog.ArgApprovalID, map[string]any{"type": "string",
			"description": "Only after the user approved the exact action in the Arianet panel: the approval_id the last answer gave."})
	}
	tools := []*Tool{
		e.searchTool(),
		{
			Name:        "describe_api",
			Title:       "Describe an Arianet API tool",
			Description: "The full description and input schema of one API tool found with search_api.",
			Schema:      Schema(map[string]any{"tool": map[string]any{"type": "string"}}, "tool"),
			Class:       catalog.ClassRead,
			Run: func(ctx context.Context, args map[string]any) *ToolResult {
				name, _ := args["tool"].(string)
				t := e.CatalogTool(name)
				var gt *Tool
				if t != nil {
					gt = e.generatedTool(t)
				}
				if gt == nil || (e.opts.Filter != nil && !e.opts.Filter.Allow(gt)) {
					return ErrorResult("Unknown tool " + name + ": find it with search_api.")
				}
				return JSONResult(map[string]any{"tool": t.Name, "description": t.Description, "class": t.Class, "scopes": t.Scopes, "input_schema": gt.Schema}, "")
			},
		},
	}
	if !e.opts.SplitCallAPI {
		return append(tools, &Tool{
			Name:  "call_api",
			Title: "Call an Arianet API tool",
			Description: "Run one API tool found with search_api with its arguments. The same rules as the tool itself apply: changes and " +
				"paid actions need the user's confirmation (confirm_token goes next to tool and arguments).",
			Schema:      callSchema,
			Class:       callClass,
			Destructive: true,
			Run: func(ctx context.Context, args map[string]any) *ToolResult {
				return e.runCall(ctx, args, false)
			},
		})
	}
	tools = append(tools, &Tool{
		Name:  "call_api_read",
		Title: "Read with an Arianet API tool",
		Description: "Run one read-only API tool found with search_api (class read) with its arguments. It never changes anything; " +
			"for changes use call_api_write.",
		Schema: Schema(map[string]any{
			"tool":      map[string]any{"type": "string"},
			"arguments": map[string]any{"type": "object"},
		}, "tool"),
		Class: catalog.ClassRead,
		Run: func(ctx context.Context, args map[string]any) *ToolResult {
			return e.runCall(ctx, args, true)
		},
	})
	if callClass != catalog.ClassRead {
		tools = append(tools, &Tool{
			Name:  "call_api_write",
			Title: "Change something with an Arianet API tool",
			Description: "Run one API tool found with search_api that changes, deletes or costs something (class write, destructive or " +
				"billable). Destructive actions need the user's confirmation (confirm_token), paid and irreversible ones the user's " +
				"approval in the Arianet panel (approval_id); reads go through call_api_read.",
			Schema:      callSchema,
			Class:       catalog.ClassDestructive,
			Destructive: true,
			Run: func(ctx context.Context, args map[string]any) *ToolResult {
				return e.runCall(ctx, args, false)
			},
		})
	}
	return tools
}

// runCall runs the API tool a meta call names. readOnly refuses anything
// but a plain read (call_api_read); a split write tool refuses reads.
func (e *Engine) runCall(ctx context.Context, args map[string]any, readOnly bool) *ToolResult {
	name, _ := args["tool"].(string)
	t := e.CatalogTool(name)
	if t == nil {
		return ErrorResult("Unknown tool " + name + ": find it with search_api.")
	}
	if why := e.unavailable(t); why != "" {
		return ErrorResult(why)
	}
	inner, _ := args["arguments"].(map[string]any)
	if inner == nil {
		inner = map[string]any{}
	}
	switch {
	case readOnly && t.Class != catalog.ClassRead:
		return ErrorResult(name + " changes something (class " + t.Class + "): run it with call_api_write.")
	case readOnly:
		delete(inner, catalog.ArgReveal)
		delete(inner, catalog.ArgConfirmToken)
		delete(inner, catalog.ArgApprovalID)
	case e.opts.SplitCallAPI && t.Class == catalog.ClassRead:
		return ErrorResult(name + " only reads: run it with call_api_read.")
	default:
		for _, k := range []string{catalog.ArgConfirmToken, catalog.ArgApprovalID} {
			if v, ok := args[k]; ok {
				inner[k] = v
			}
		}
	}
	return e.RunGenerated(ctx, t, inner, false)
}
