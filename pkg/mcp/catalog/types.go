// Package catalog turns the published OpenAPI descriptions of every
// Arianet product API (vendored in specs/, refreshed by
// scripts/refresh-specs.sh) into the MCP tools `arianet mcp` serves: one
// tool per operation, with its input schema, the token scope it needs and a
// safety class (read, write, destructive or billable).
//
// The catalog is generated at build time (go generate ./pkg/mcp/...)
// and embedded, so every release serves a reviewed, reproducible tool set;
// a CI check fails when a spec operation or a gateway product has no tool.
package catalog

import "encoding/json"

// Safety classes, from harmless to the one that costs money.
const (
	ClassRead        = "read"
	ClassWrite       = "write"
	ClassDestructive = "destructive"
	ClassBillable    = "billable"
)

// LegacyKey is the product name of the gateway's own /api/v1 API (the
// original VPS API with SSH keys, firewalls, wallet, invoices and tokens).
const LegacyKey = "api"

// Catalog is the generated tool set.
type Catalog struct {
	Version  int       `json:"version"`
	Products []Product `json:"products"`
	Tools    []Tool    `json:"tools"`
}

// Product is one API behind the gateway.
type Product struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Prefix string `json:"prefix"` // e.g. /baas/v1, /api/v1
	// Relayed is true for the products the gateway relays per region
	// (they take the Arianet-Region header).
	Relayed bool     `json:"relayed"`
	Scopes  []string `json:"scopes"`
	Spec    string   `json:"spec"` // the vendored file, e.g. specs/baas.json
	SpecSHA string   `json:"spec_sha256"`
}

// Tool is one operation as an MCP tool.
type Tool struct {
	Name        string `json:"name"`
	Product     string `json:"product"`
	OperationID string `json:"operation_id"`
	Method      string `json:"method"`
	Path        string `json:"path"` // under the product prefix
	Title       string `json:"title"`
	Description string `json:"description"`

	Class       string `json:"class"`
	Destructive bool   `json:"destructive,omitempty"`
	// Why explains the class (reviewed in the golden tests).
	Why string `json:"why"`

	// Scopes are the token scopes of which any one allows the call; empty
	// with Public false means only an unrestricted token can.
	Scopes     []string `json:"scopes,omitempty"`
	Permission string   `json:"permission,omitempty"`
	Public     bool     `json:"public,omitempty"`

	Params []Param `json:"params,omitempty"`
	Body   *Body   `json:"body,omitempty"`
	// Reveal is true for an operation that exists to show a secret: its
	// answer is shown only when the caller sets reveal=true.
	Reveal bool `json:"reveal,omitempty"`
	// Stream is true for a server-sent event stream (read for a while).
	Stream bool `json:"stream,omitempty"`
	// Binary is true when the answer may be a file rather than JSON.
	Binary bool `json:"binary,omitempty"`
	// Unsupported explains why the operation cannot run over MCP
	// (a WebSocket); the tool then answers with that explanation.
	Unsupported string `json:"unsupported,omitempty"`
	// Idempotency is true when the operation takes an Idempotency-Key.
	Idempotency bool `json:"idempotency,omitempty"`

	Price *PriceRef `json:"price,omitempty"`

	InputSchema json.RawMessage `json:"input_schema"`
}

// Param is a path, query or header parameter and the input property that
// carries it.
type Param struct {
	Name     string `json:"name"`
	Arg      string `json:"arg"`
	In       string `json:"in"` // path | query | header
	Required bool   `json:"required,omitempty"`
}

// Body describes the request body.
type Body struct {
	ContentType string `json:"content_type"`
	Required    bool   `json:"required,omitempty"`
	// Binary bodies are read from a local file (input body_file).
	Binary bool `json:"binary,omitempty"`
}

// PriceRef is how to price a billable call before it is confirmed: another
// tool, called with the billable call's own arguments.
type PriceRef struct {
	Tool string `json:"tool"`
	// Args maps the price tool's inputs to the billable call's:
	// "path:<arg>" / "body:<field>".
	Args map[string]string `json:"args,omitempty"`
	// SendBody passes the billable call's body as is (a quote endpoint).
	SendBody bool `json:"send_body,omitempty"`
	// Filter keeps the list items whose field equals a body field:
	// {"id": "plan_id"} keeps the plan the order names.
	Filter map[string]string `json:"filter,omitempty"`
}

// Input property names the server adds to generated tools.
const (
	ArgBody         = "body"
	ArgBodyFile     = "body_file"
	ArgRegion       = "region"
	ArgConfirmToken = "confirm_token"
	ArgReveal       = "reveal"
	ArgSaveTo       = "save_to"
	ArgWaitSeconds  = "wait_seconds"
	// ArgApprovalID carries the id of an approval the user gave out of
	// band (in the Arianet panel) for a paid or irreversible action.
	ArgApprovalID = "approval_id"
)

var reservedArgs = map[string]bool{
	ArgBody: true, ArgBodyFile: true, ArgRegion: true, ArgConfirmToken: true,
	ArgReveal: true, ArgSaveTo: true, ArgWaitSeconds: true, ArgApprovalID: true,
}
