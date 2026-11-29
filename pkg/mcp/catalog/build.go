package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// CatalogVersion changes when the catalog's shape changes.
const CatalogVersion = 1

// maxToolDescription bounds a tool's own text (the footer comes on top).
const maxToolDescription = 480

// Spec is one vendored OpenAPI file.
type Spec struct {
	Key  string // product key: "api" for /api/v1, else the gateway key
	File string // path as recorded in the catalog, e.g. specs/baas.json
	Data []byte // JSON or YAML
}

var methods = []string{"get", "post", "put", "patch", "delete"}

// Build generates the catalog from the gateway description and one spec
// per product. Every product the gateway serves needs a spec.
func Build(gw *Gateway, specs []Spec) (*Catalog, error) {
	byKey := map[string]Spec{}
	for _, s := range specs {
		byKey[s.Key] = s
	}
	cat := &Catalog{Version: CatalogVersion}

	order := []string{LegacyKey}
	for _, s := range gw.Services {
		order = append(order, s.Key)
	}
	for _, key := range order {
		spec, ok := byKey[key]
		if !ok {
			return nil, fmt.Errorf("no vendored spec for product %q (run scripts/refresh-specs.sh)", key)
		}
		doc, err := decodeSpec(spec.Data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", spec.File, err)
		}
		sum := sha256.Sum256(spec.Data)
		p := Product{Key: key, Spec: spec.File, SpecSHA: hex.EncodeToString(sum[:])}
		var relay *GatewayRelay
		if key == LegacyKey {
			p.Prefix = "/api/v1"
			seen := map[string]bool{}
			for _, r := range gw.Legacy {
				if r.Scope != "" && !seen[r.Scope] {
					seen[r.Scope] = true
					p.Scopes = append(p.Scopes, r.Scope)
				}
			}
		} else {
			for i := range gw.Services {
				if gw.Services[i].Key == key {
					relay = &gw.Services[i]
				}
			}
			p.Prefix = relay.Prefix()
			p.Relayed = true
			for _, g := range relay.Grants {
				p.Scopes = append(p.Scopes, g.Scope)
			}
		}
		if info, ok := doc["info"].(map[string]any); ok {
			p.Title, _ = info["title"].(string)
		}
		if p.Title == "" {
			p.Title = key
		}
		tools, err := buildProduct(p, relay, gw, doc)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", spec.File, err)
		}
		cat.Products = append(cat.Products, p)
		cat.Tools = append(cat.Tools, tools...)
	}
	return cat, nil
}

// decodeSpec reads JSON or YAML into plain JSON values.
func decodeSpec(data []byte) (map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err == nil {
		return doc, nil
	}
	var y any
	if err := yaml.Unmarshal(data, &y); err != nil {
		return nil, fmt.Errorf("not JSON or YAML: %w", err)
	}
	b, err := json.Marshal(normalizeYAML(y))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = normalizeYAML(x)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[fmt.Sprint(k)] = normalizeYAML(x)
		}
		return out
	case []any:
		for i, x := range t {
			t[i] = normalizeYAML(x)
		}
		return t
	}
	return v
}

func buildProduct(p Product, relay *GatewayRelay, gw *Gateway, doc map[string]any) ([]Tool, error) {
	r := &resolver{doc: doc}
	paths, _ := doc["paths"].(map[string]any)
	pathNames := make([]string, 0, len(paths))
	for k := range paths {
		pathNames = append(pathNames, k)
	}
	sort.Strings(pathNames)

	var tools []Tool
	names := map[string]bool{}
	for _, path := range pathNames {
		item, _ := paths[path].(map[string]any)
		item = r.deref(item)
		for _, m := range methods {
			raw, ok := item[m].(map[string]any)
			if !ok {
				continue
			}
			t, err := buildTool(p, relay, gw, r, path, strings.ToUpper(m), item, raw)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", strings.ToUpper(m), path, err)
			}
			base := t.Name
			for i := 2; names[t.Name]; i++ {
				t.Name = fmt.Sprintf("%s_%d", base, i)
			}
			names[t.Name] = true
			tools = append(tools, t)
		}
	}
	for i := range tools {
		if tools[i].Class == ClassBillable {
			tools[i].Price = priceFor(tools[i], tools)
		}
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	return tools, nil
}

var nonName = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// ToolName is <product>_<operationId>, sanitized to MCP's tool name
// characters and 64 bytes.
func ToolName(product, operationID string) string {
	n := product + "_" + strings.Trim(nonName.ReplaceAllString(operationID, "_"), "_")
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

// deriveOperationID names an operation that has no operationId from its
// method and path: GET /messages/{message} is getMessagesByMessage.
func deriveOperationID(method, path string) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	for _, s := range strings.Split(path, "/") {
		if s == "" {
			continue
		}
		if strings.HasPrefix(s, "{") {
			b.WriteString("By")
			s = strings.Trim(s, "{}")
		}
		for _, w := range regexp.MustCompile(`[^A-Za-z0-9]+`).Split(s, -1) {
			if w == "" {
				continue
			}
			b.WriteString(strings.ToUpper(w[:1]) + w[1:])
		}
	}
	return b.String()
}

func buildTool(p Product, relay *GatewayRelay, gw *Gateway, r *resolver, path, method string, item, op map[string]any) (Tool, error) {
	opID, _ := op["operationId"].(string)
	if opID == "" {
		opID = deriveOperationID(method, path)
	}
	summary, _ := op["summary"].(string)
	desc, _ := op["description"].(string)
	t := Tool{
		Name:        ToolName(p.Key, opID),
		Product:     p.Key,
		OperationID: opID,
		Method:      method,
		Path:        path,
		Title:       cut(firstNonEmpty(summary, opID), 120),
	}
	perm, _ := op["x-permission"].(string)
	if perm == "" {
		perm, _ = op["x-iam-action"].(string)
	}
	t.Permission = perm

	var tags []string
	if tl, ok := op["tags"].([]any); ok {
		for _, x := range tl {
			if s, ok := x.(string); ok {
				tags = append(tags, s)
			}
		}
	}
	var codes []string
	if cl, ok := op["x-codes"].([]any); ok {
		for _, x := range cl {
			if s, ok := x.(string); ok {
				codes = append(codes, s)
			}
		}
	}
	var responses []string
	binary, stream := false, false
	if rs, ok := op["responses"].(map[string]any); ok {
		for code, rv := range rs {
			responses = append(responses, code)
			if !strings.HasPrefix(code, "2") {
				continue
			}
			resp := r.deref(asMap(rv))
			if content, ok := resp["content"].(map[string]any); ok {
				for ct := range content {
					switch {
					case strings.HasPrefix(ct, "text/event-stream"):
						stream = true
					case !isJSONType(ct):
						binary = true
					}
				}
			}
		}
		sort.Strings(responses)
	}
	if strings.HasSuffix(path, "/events") && method == "GET" {
		// The gateway streams every GET .../events (wantsStream).
		stream = true
	}
	t.Stream = stream
	t.Binary = binary && !stream
	if strings.HasSuffix(path, "/ws") || strings.Contains(strings.ToLower(summary), "websocket") {
		t.Unsupported = "a WebSocket, which MCP tools cannot hold open; use the panel or the CLI for an interactive console"
	}

	// Scopes, and whether the gateway serves the path without a token.
	create := false
	if relay == nil {
		route, ok := findRoute(gw.Legacy, method, path)
		if !ok {
			return t, fmt.Errorf("the gateway has no /api/v1 route for it")
		}
		if route.Scope != "" {
			t.Scopes = []string{route.Scope}
		}
		create = route.Create
	} else {
		for _, pp := range relay.PublicPaths {
			if method == "GET" && pp == path {
				t.Public = true
			}
		}
		for _, cp := range relay.CreatePaths {
			if method == "POST" && cp == path {
				create = true
			}
		}
		if !t.Public {
			for _, g := range relay.Grants {
				if perm == "" || contains(g.Actions, perm) {
					t.Scopes = append(t.Scopes, g.Scope)
				}
			}
		}
	}

	t.Class, t.Destructive, t.Why = Classify(OpInfo{
		Product: p.Key, Method: method, Path: path, OperationID: opID,
		Summary: summary, Description: desc, Tags: tags, Permission: perm,
		Codes: codes, Responses: responses, Create: create,
	})
	if t.Class == ClassRead && t.Destructive {
		t.Destructive = false
	}
	t.Reveal = IsReveal(method, path, opID)

	// Inputs.
	props := map[string]any{}
	var required []string
	params := map[string]map[string]any{}
	var paramOrder []string
	addParams := func(list any) {
		l, _ := list.([]any)
		for _, x := range l {
			pm := r.deref(asMap(x))
			name, _ := pm["name"].(string)
			in, _ := pm["in"].(string)
			if name == "" || in == "" || in == "cookie" {
				continue
			}
			key := in + ":" + name
			if _, ok := params[key]; !ok {
				paramOrder = append(paramOrder, key)
			}
			params[key] = pm
		}
	}
	addParams(item["parameters"])
	addParams(op["parameters"])
	for _, key := range paramOrder {
		pm := params[key]
		name, _ := pm["name"].(string)
		in, _ := pm["in"].(string)
		if in == "header" && strings.EqualFold(name, "Idempotency-Key") {
			t.Idempotency = true
			continue
		}
		if in == "header" && (strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Arianet-Region")) {
			continue
		}
		arg := name
		if in == "header" {
			arg = "header_" + strings.ToLower(nonName.ReplaceAllString(name, "_"))
		}
		if reservedArgs[arg] || props[arg] != nil {
			arg = in + "_" + arg
		}
		req, _ := pm["required"].(bool)
		if in == "path" {
			req = true
		}
		ps := r.schema(pm["schema"], 1, nil)
		if len(ps) == 0 {
			ps = map[string]any{"type": "string"}
		}
		if d, ok := pm["description"].(string); ok && d != "" {
			ps["description"] = cut(d, maxSchemaDescription)
		}
		if in == "path" {
			// A path segment is sent as text whatever its type.
			ps = pathParamSchema(ps)
		}
		props[arg] = ps
		if req {
			required = append(required, arg)
		}
		t.Params = append(t.Params, Param{Name: name, Arg: arg, In: in, Required: req})
	}

	if rb, ok := op["requestBody"].(map[string]any); ok {
		rb = r.deref(rb)
		content, _ := rb["content"].(map[string]any)
		ct := pickContentType(content)
		if ct != "" {
			breq, _ := rb["required"].(bool)
			body := &Body{ContentType: ct, Required: breq, Binary: !isJSONType(ct)}
			t.Body = body
			if body.Binary {
				props[ArgBodyFile] = map[string]any{
					"type":        "string",
					"description": "Path of a local file sent as the request body (" + ct + ").",
				}
				if breq {
					required = append(required, ArgBodyFile)
				}
			} else {
				media := asMap(content[ct])
				bs := r.schema(media["schema"], 1, nil)
				if len(bs) == 0 {
					bs = map[string]any{"type": "object"}
				}
				if d, ok := rb["description"].(string); ok && d != "" && bs["description"] == nil {
					bs["description"] = cut(d, maxSchemaDescription)
				}
				props[ArgBody] = bs
				if breq {
					required = append(required, ArgBody)
				}
			}
		}
	}

	if p.Relayed {
		props[ArgRegion] = map[string]any{
			"type":        "string",
			"description": "Regional install, e.g. iran-1 (default: the product's default).",
		}
	}
	if t.Class != ClassRead {
		props[ArgConfirmToken] = map[string]any{
			"type":        "string",
			"description": "Only after the user approved the exact action this tool's first answer showed: that answer's token.",
		}
	}
	if t.Reveal {
		props[ArgReveal] = map[string]any{
			"type":        "boolean",
			"description": "Show the secret: only when the user explicitly asked to see it (needs their confirmation).",
		}
	}
	if t.Binary {
		props[ArgSaveTo] = map[string]any{
			"type":        "string",
			"description": "Local file path to save a file answer to (it is not printed).",
		}
	}
	if t.Stream {
		props[ArgWaitSeconds] = map[string]any{
			"type":        "integer",
			"minimum":     1,
			"maximum":     60,
			"description": "How long to collect events before answering (default 10).",
		}
	}
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	b, err := json.Marshal(schema)
	if err != nil {
		return t, err
	}
	t.InputSchema = b
	t.Description = describe(p, t, summary, desc)
	return t, nil
}

func describe(p Product, t Tool, summary, desc string) string {
	text := strings.TrimSpace(summary)
	if d := strings.TrimSpace(desc); d != "" && !strings.HasPrefix(d, "Requires the `") {
		if text != "" {
			text += ". "
		}
		text += d
	}
	text = cut(strings.Join(strings.Fields(text), " "), maxToolDescription)
	var foot []string
	foot = append(foot, "API: "+t.Method+" "+p.Prefix+t.Path)
	switch {
	case t.Public:
		foot = append(foot, "no token needed")
	case len(t.Scopes) == 1:
		foot = append(foot, "token scope: "+t.Scopes[0])
	case len(t.Scopes) > 1:
		foot = append(foot, "token scope: one of "+strings.Join(t.Scopes, ", "))
	case p.Key == LegacyKey:
		foot = append(foot, "any API token")
	default:
		foot = append(foot, "needs an unrestricted token")
	}
	switch t.Class {
	case ClassRead:
		foot = append(foot, "read-only")
	case ClassWrite:
		foot = append(foot, "changes state: needs the user's confirmation")
	case ClassDestructive:
		foot = append(foot, "DESTRUCTIVE: needs the user's confirmation")
	case ClassBillable:
		s := "COSTS MONEY: shows the price and needs the user's explicit yes"
		if t.Destructive {
			s += "; also destructive"
		}
		foot = append(foot, s)
	}
	if t.Unsupported != "" {
		foot = append(foot, "not callable over MCP: "+t.Unsupported)
	}
	return text + "\n[" + p.Key + "] " + strings.Join(foot, "; ") + "."
}

func pathParamSchema(ps map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range ps {
		out[k] = v
	}
	switch out["type"] {
	case "integer", "number":
		// Accept both: a model often passes an id as a number.
		out["type"] = []any{"string", "integer"}
		delete(out, "format")
	}
	return out
}

func pickContentType(content map[string]any) string {
	if len(content) == 0 {
		return ""
	}
	if _, ok := content["application/json"]; ok {
		return "application/json"
	}
	keys := make([]string, 0, len(content))
	for k := range content {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if isJSONType(k) {
			return k
		}
	}
	return keys[0]
}

func isJSONType(ct string) bool {
	ct = strings.ToLower(ct)
	return strings.HasPrefix(ct, "application/json") || strings.HasSuffix(strings.SplitN(ct, ";", 2)[0], "+json")
}

func findRoute(routes []LegacyRoute, method, path string) (LegacyRoute, bool) {
	for _, r := range routes {
		if r.Method == method && samePath(r.Path, path) {
			return r, true
		}
	}
	return LegacyRoute{}, false
}

// samePath compares two OpenAPI paths ignoring parameter names.
func samePath(a, b string) bool {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		ap, bp := strings.HasPrefix(as[i], "{"), strings.HasPrefix(bs[i], "{")
		if ap != bp || (!ap && as[i] != bs[i]) {
			return false
		}
	}
	return true
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if strings.TrimSpace(x) != "" {
			return strings.TrimSpace(x)
		}
	}
	return ""
}
