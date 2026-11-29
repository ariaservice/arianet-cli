package engine

import "encoding/json"

// Resource is a static document the server offers the model (a guide).
type Resource struct {
	URI         string
	Name        string
	Title       string
	Description string
	MimeType    string // default text/markdown
	Text        string
}

// Prompt is a prompt template without arguments: one user message.
type Prompt struct {
	Name        string
	Title       string
	Description string
	Text        string
}

func (e *Engine) capabilities() map[string]any {
	caps := map[string]any{"tools": map[string]any{"listChanged": false}}
	if len(e.opts.Resources) > 0 {
		caps["resources"] = map[string]any{"listChanged": false, "subscribe": false}
	}
	if len(e.opts.Prompts) > 0 {
		caps["prompts"] = map[string]any{"listChanged": false}
	}
	return caps
}

func (r Resource) mime() string {
	if r.MimeType == "" {
		return "text/markdown"
	}
	return r.MimeType
}

func (e *Engine) listResources() map[string]any {
	list := make([]map[string]any, 0, len(e.opts.Resources))
	for _, r := range e.opts.Resources {
		entry := map[string]any{"uri": r.URI, "name": r.Name, "mimeType": r.mime()}
		if r.Title != "" {
			entry["title"] = r.Title
		}
		if r.Description != "" {
			entry["description"] = r.Description
		}
		list = append(list, entry)
	}
	return map[string]any{"resources": list}
}

func (e *Engine) readResource(params json.RawMessage) (any, *RPCError) {
	var p struct {
		URI string `json:"uri"`
	}
	if json.Unmarshal(params, &p) != nil || p.URI == "" {
		return nil, &RPCError{Code: ErrInvalidParams, Message: "invalid params: uri is required"}
	}
	for _, r := range e.opts.Resources {
		if r.URI == p.URI {
			return map[string]any{"contents": []map[string]any{{"uri": r.URI, "mimeType": r.mime(), "text": r.Text}}}, nil
		}
	}
	// -32002 is the protocol's "resource not found".
	return nil, &RPCError{Code: -32002, Message: "resource not found: " + p.URI}
}

func (e *Engine) listPrompts() map[string]any {
	list := make([]map[string]any, 0, len(e.opts.Prompts))
	for _, p := range e.opts.Prompts {
		entry := map[string]any{"name": p.Name, "arguments": []any{}}
		if p.Title != "" {
			entry["title"] = p.Title
		}
		if p.Description != "" {
			entry["description"] = p.Description
		}
		list = append(list, entry)
	}
	return map[string]any{"prompts": list}
}

func (e *Engine) getPrompt(params json.RawMessage) (any, *RPCError) {
	var p struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(params, &p) != nil || p.Name == "" {
		return nil, &RPCError{Code: ErrInvalidParams, Message: "invalid params: name is required"}
	}
	for _, pr := range e.opts.Prompts {
		if pr.Name == p.Name {
			return map[string]any{
				"description": pr.Description,
				"messages":    []map[string]any{{"role": "user", "content": map[string]any{"type": "text", "text": pr.Text}}},
			}, nil
		}
	}
	return nil, &RPCError{Code: ErrInvalidParams, Message: "unknown prompt: " + p.Name}
}
