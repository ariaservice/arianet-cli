package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// generatedTool is the tool of one API operation. Without Files, an
// upload that needs a local file is not served and save_to is not offered.
func (e *Engine) generatedTool(ct *catalog.Tool) *Tool {
	schema := ct.InputSchema
	if e.opts.Files == nil {
		if ct.Body != nil && ct.Body.Binary && ct.Body.Required {
			return nil
		}
		schema = withoutProps(schema, catalog.ArgBodyFile, catalog.ArgSaveTo)
	}
	return &Tool{
		Name:        ct.Name,
		Title:       ct.Title,
		Description: ct.Description,
		Schema:      schema,
		Class:       ct.Class,
		Destructive: ct.Destructive,
		Product:     ct.Product,
		Scopes:      ct.Scopes,
		Gen:         ct,
		Run: func(ctx context.Context, args map[string]any) *ToolResult {
			return e.RunGenerated(ctx, ct, args, false)
		},
	}
}

// withProp adds an input property to a JSON schema.
func withProp(schema json.RawMessage, name string, prop map[string]any) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(schema, &m) != nil {
		return schema
	}
	props, _ := m["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		m["properties"] = props
	}
	if _, ok := props[name]; ok {
		return schema
	}
	props[name] = prop
	b, err := json.Marshal(m)
	if err != nil {
		return schema
	}
	return b
}

// withoutProps removes input properties from a JSON schema.
func withoutProps(schema json.RawMessage, names ...string) json.RawMessage {
	var m map[string]any
	if json.Unmarshal(schema, &m) != nil {
		return schema
	}
	props, _ := m["properties"].(map[string]any)
	changed := false
	for _, n := range names {
		if _, ok := props[n]; ok {
			delete(props, n)
			changed = true
		}
	}
	if !changed {
		return schema
	}
	if req, ok := m["required"].([]any); ok {
		kept := make([]any, 0, len(req))
		for _, r := range req {
			if !contains(names, fmt.Sprint(r)) {
				kept = append(kept, r)
			}
		}
		m["required"] = kept
	}
	b, err := json.Marshal(m)
	if err != nil {
		return schema
	}
	return b
}

// prepared is a generated tool's request, built from its arguments.
type prepared struct {
	product catalog.Product
	region  string
	req     Request
	body    any // the JSON body as sent, for showing it
	bodyLen int64
}

// prepare builds the request of a generated tool call.
func (e *Engine) prepare(t *catalog.Tool, args map[string]any) (*prepared, error) {
	prod, ok := e.prods[t.Product]
	if !ok {
		return nil, fmt.Errorf("unknown product %s", t.Product)
	}
	known := map[string]bool{catalog.ArgConfirmToken: true, catalog.ArgApprovalID: true}
	for _, p := range t.Params {
		known[p.Arg] = true
	}
	if t.Body != nil {
		known[catalog.ArgBody] = true
		if e.opts.Files != nil {
			known[catalog.ArgBodyFile] = true
		}
	}
	if prod.Relayed {
		known[catalog.ArgRegion] = true
	}
	if t.Reveal {
		known[catalog.ArgReveal] = true
	}
	if t.Binary && e.opts.Files != nil {
		known[catalog.ArgSaveTo] = true
	}
	if t.Stream {
		known[catalog.ArgWaitSeconds] = true
	}
	var unknown []string
	for k := range args {
		if !known[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("unknown argument(s) %s (body fields go inside %q)", strings.Join(unknown, ", "), catalog.ArgBody)
	}

	p := &prepared{product: prod}
	path := t.Path
	q := url.Values{}
	headers := map[string]string{}
	for _, prm := range t.Params {
		v, ok := args[prm.Arg]
		if !ok || v == nil {
			if prm.Required {
				return nil, fmt.Errorf("missing required argument %q", prm.Arg)
			}
			continue
		}
		switch prm.In {
		case "path":
			str, err := ScalarText(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prm.Arg, err)
			}
			str = strings.TrimSpace(str)
			if str == "" || str == "." || str == ".." || strings.ContainsAny(str, "/\\?#") {
				return nil, fmt.Errorf("invalid %s %q", prm.Arg, str)
			}
			path = strings.ReplaceAll(path, "{"+prm.Name+"}", url.PathEscape(str))
		case "query":
			if list, ok := v.([]any); ok {
				for _, item := range list {
					str, err := ScalarText(item)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", prm.Arg, err)
					}
					q.Add(prm.Name, str)
				}
				continue
			}
			str, err := ScalarText(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prm.Arg, err)
			}
			q.Set(prm.Name, str)
		case "header":
			str, err := ScalarText(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prm.Arg, err)
			}
			headers[prm.Name] = str
		}
	}
	if strings.Contains(path, "{") {
		return nil, fmt.Errorf("path %s has an argument without a value", path)
	}
	if prod.Relayed {
		if r, ok := args[catalog.ArgRegion].(string); ok {
			p.region = strings.TrimSpace(r)
		}
	}
	p.req = Request{Method: t.Method, Path: path, Query: q, Headers: headers, Agent: e.opts.Agent}

	if t.Body != nil {
		if t.Body.Binary {
			file, _ := args[catalog.ArgBodyFile].(string)
			if file == "" {
				if t.Body.Required {
					return nil, fmt.Errorf("missing required argument %q", catalog.ArgBodyFile)
				}
			} else {
				if e.opts.Files == nil {
					return nil, fmt.Errorf("%s is not available over this connection", catalog.ArgBodyFile)
				}
				f, fp, err := e.opts.Files.Read(file)
				if err != nil {
					return nil, err
				}
				p.req.Body = bytes.NewReader(f)
				p.req.BodySize = int64(len(f))
				p.req.ContentType = t.Body.ContentType
				p.body = fmt.Sprintf("(file %s, %d bytes, %s)", fp, len(f), t.Body.ContentType)
				p.bodyLen = int64(len(f))
			}
		} else if b, ok := args[catalog.ArgBody]; ok && b != nil {
			raw, err := json.Marshal(b)
			if err != nil {
				return nil, fmt.Errorf("body: %w", err)
			}
			p.req.Body = bytes.NewReader(raw)
			p.req.BodySize = int64(len(raw))
			p.req.ContentType = t.Body.ContentType
			p.body = b
			p.bodyLen = int64(len(raw))
		} else if t.Body.Required {
			return nil, fmt.Errorf("missing required argument %q", catalog.ArgBody)
		}
	}
	if t.Stream {
		secs := 10
		if n, ok := AsInt(args[catalog.ArgWaitSeconds]); ok && n > 0 {
			secs = min(n, 60)
		}
		p.req.StreamFor = time.Duration(secs) * time.Second
	}
	return p, nil
}

// ScalarText is a parameter value as sent in a path, query or header.
func ScalarText(v any) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case json.Number:
		return t.String(), nil
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(t), nil
	case nil:
		return "", nil
	default:
		b, err := json.Marshal(t)
		return string(b), err
	}
}

// actionText is the exact call, for the user to approve.
func (e *Engine) actionText(t *catalog.Tool, p *prepared) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", t.Name, t.Title)
	u := strings.TrimRight(e.caller.BaseURL(), "/") + p.product.Prefix + p.req.Path
	if len(p.req.Query) > 0 {
		u += "?" + p.req.Query.Encode()
	}
	fmt.Fprintf(&b, "%s %s", t.Method, u)
	if p.region != "" {
		fmt.Fprintf(&b, "\nRegion: %s", p.region)
	}
	if p.body != nil {
		if str, ok := p.body.(string); ok {
			b.WriteString("\nBody: " + str)
		} else {
			shown, _ := Redact(p.body)
			raw, _ := json.MarshalIndent(shown, "", "  ")
			b.WriteString("\nBody:\n" + capConfirmText(string(raw)))
		}
	}
	return b.String()
}

func capConfirmText(s string) string {
	const max = 6 << 10
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n… (body cut; it is sent in full)"
}

// RunGenerated performs one API operation. approved is true when the
// caller (a task that asked once for several calls) already obtained the
// user's approval.
func (e *Engine) RunGenerated(ctx context.Context, t *catalog.Tool, args map[string]any, approved bool) *ToolResult {
	if t.Unsupported != "" {
		return ErrorResult(t.Name + " cannot run over MCP: " + t.Unsupported + ".")
	}
	p, err := e.prepare(t, args)
	if err != nil {
		return ErrorResult("Invalid arguments for " + t.Name + ": " + err.Error())
	}
	reveal, _ := args[catalog.ArgReveal].(bool)
	reveal = reveal && t.Reveal

	needsApproval := t.Class != catalog.ClassRead || reveal
	if needsApproval && !approved {
		c := Confirmation{Tool: t.Name, Class: t.Class, Destructive: t.Destructive, Action: e.actionText(t, p), Tier: e.TierOf(t.Name)}
		if t.Class == catalog.ClassRead {
			c.Class = catalog.ClassWrite
			c.Tier = TierConfirm
		}
		if reveal {
			c.Note = "The answer will show a secret in this conversation."
		}
		if t.Class == catalog.ClassBillable {
			c.Price = e.PriceText(ctx, t, args)
			if c.Tier == TierPanel {
				if v, ok := e.priceValue(ctx, t, args); ok {
					// A plan priced per billing mode (vps): the order's mode.
					if body, _ := args[catalog.ArgBody].(map[string]any); body != nil {
						mode, _ := body["billing_mode"].(string)
						v = BillingView(v, mode)
					} else {
						v = BillingView(v, "")
					}
					if n, ok := PanelPrice(v); ok {
						rial, _ := PanelPriceRial(v)
						count := orderCount(args)
						// total is the approval wire's amount, in Toman by
						// backend contract (daily spend cap); totalRial is
						// what the customer and the AI client read.
						total := n * count
						totalRial := rial * count
						c.Price = planSummary(v, rial, count)
						// An hourly plan takes only its first hours at once:
						// that is what the daily spend cap counts (#1663).
						if first, hours, ok := FirstCharge(v); ok {
							firstRial, _, _ := FirstChargeRial(v)
							total = first * count
							totalRial = firstRial * count
							c.Price += "\n" + FirstChargeLineFa(totalRial, hours)
						}
						c.Amount = &total
						c.AmountRial = &totalRial
					}
				}
			}
		}
		if c.Tier == TierPanel {
			c.Title = panelTitle(t)
		}
		ok, key, res := e.Approve(ctx, c, args)
		if !ok {
			return res
		}
		if t.Idempotency && key != "" {
			p.req.Headers["Idempotency-Key"] = key
		}
	}
	return e.execute(ctx, t, p, args, reveal)
}

func (e *Engine) execute(ctx context.Context, t *catalog.Tool, p *prepared, args map[string]any, reveal bool) *ToolResult {
	resp, err := e.caller.Call(ctx, p.product, p.region, p.req)
	if err != nil {
		return e.APIErrorResult(t, err)
	}
	return e.FormatAnswer(t, resp, args, reveal)
}

// APIErrorResult explains a failed call of t: the API's refusal with what
// to do about it (scope, token, balance, identity), or the transport error.
func (e *Engine) APIErrorResult(t *catalog.Tool, err error) *ToolResult {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		if errors.Is(err, context.Canceled) {
			return ErrorResult("Cancelled.")
		}
		return ErrorResult(t.Name + " failed: " + err.Error())
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s failed: HTTP %d %s: %s", t.Name, apiErr.Status, apiErr.Code, apiErr.Message)
	if apiErr.Reason != "" {
		b.WriteString(" (" + apiErr.Reason + ")")
	}
	switch strings.ToUpper(apiErr.Code) {
	case "INSUFFICIENT_SCOPE", "FORBIDDEN":
		if len(t.Scopes) > 0 {
			b.WriteString("\nThe API token needs the scope " + strings.Join(t.Scopes, " or ") + ". " + e.opts.ScopeHint)
		}
	case "UNAUTHORIZED":
		b.WriteString("\n" + e.opts.AuthHint)
	case "INSUFFICIENT_BALANCE":
		b.WriteString("\nThe wallet balance is too low: top up in the panel, then try again.")
	case "IDENTITY_NEEDED", "IDENTITY_HOLD":
		b.WriteString("\n" + identityHint(apiErr.Body))
	}
	if apiErr.RetryAfter > 0 {
		fmt.Fprintf(&b, "\nRetry after %d seconds.", apiErr.RetryAfter)
	}
	if len(apiErr.Body) > 0 {
		if v, ok := DecodeJSON(apiErr.Body); ok {
			v, _ = Redact(v)
			b.WriteString("\n" + CapText(Render(v)))
		}
	}
	return ErrorResult(b.String())
}

// DefaultIdentityURL is the panel page where the account verifies its identity.
const DefaultIdentityURL = "https://panel.ariaservice.net/users/identify"

// identityHint tells the AI, in Persian for the user, that the account must
// verify its identity in the panel first, with the link: the refusal's own
// verify_url when it names an Arianet page (BaaS's comes back to the create
// page, arianet-infra-tasks#1471), else the panel's identity page.
func identityHint(body json.RawMessage) string {
	link := DefaultIdentityURL
	var refusal struct {
		VerifyURL string `json:"verify_url"`
	}
	if len(body) > 0 && json.Unmarshal(body, &refusal) == nil && isArianetPage(refusal.VerifyURL) {
		link = refusal.VerifyURL
	}
	return "Tell the user, in Persian: «احراز هویت حساب کاربری شما انجام نشده است. لطفاً ابتدا از این لینک در پنل آریانت احراز هویت کنید: " +
		link + " ؛ پس از تأیید هویت، همین کار را دوباره انجام دهید.» Do not retry before the user confirms the verification is done."
}

// isArianetPage reports whether raw is an https page of ariaservice.net.
func isArianetPage(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "ariaservice.net" || strings.HasSuffix(host, ".ariaservice.net")
}

// FormatAnswer shows an API answer: secrets redacted (or saved to a
// private file when a change returns them once), long lists cut with a
// pagination hint, files saved or described.
func (e *Engine) FormatAnswer(t *catalog.Tool, resp *Response, args map[string]any, reveal bool) *ToolResult {
	ct := strings.ToLower(resp.ContentType)
	isJSON := strings.Contains(ct, "json") || ct == ""
	if !isJSON && !strings.HasPrefix(ct, "text/") || (t.Binary && !strings.Contains(ct, "json")) {
		if e.opts.Files == nil {
			return TextResult(fmt.Sprintf("HTTP %d: a file of %d bytes (%s). Download it in the Arianet panel or with the arianet CLI.", resp.Status, len(resp.Body), resp.ContentType))
		}
		if dest, _ := args[catalog.ArgSaveTo].(string); dest != "" {
			fp, err := e.opts.Files.Save(dest, resp.Body)
			if errors.Is(err, ErrExists) {
				return ErrorResult(fp + " exists already; choose another save_to path.")
			}
			if err != nil {
				return ErrorResult("Could not save the answer: " + err.Error())
			}
			return TextResult(fmt.Sprintf("Saved %d bytes (%s) to %s.", len(resp.Body), resp.ContentType, fp))
		}
		return TextResult(fmt.Sprintf("HTTP %d: a file of %d bytes (%s). Call again with save_to=<path> to save it.", resp.Status, len(resp.Body), resp.ContentType))
	}
	if t.Stream || strings.HasPrefix(ct, "text/event-stream") {
		text := string(resp.Body)
		if v, f := RedactText(text); f {
			text = v
		}
		note := ""
		if resp.Truncated {
			note = "\n(stream closed after the wait; call again for later events)"
		}
		return TextResult(CapText(text) + note)
	}
	v, ok := DecodeJSON(resp.Body)
	if !ok {
		if len(bytes.TrimSpace(resp.Body)) == 0 {
			return TextResult(fmt.Sprintf("HTTP %d: done (no content).", resp.Status))
		}
		text, _ := RedactText(string(resp.Body))
		return TextResult(fmt.Sprintf("HTTP %d:\n%s", resp.Status, CapText(text)))
	}

	var notes []string
	if !reveal {
		red, found := Redact(v)
		if found {
			if t.Class != catalog.ClassRead && !t.Reveal {
				// Shown once by the API (a new key, a root password): keep it
				// for the user, out of the conversation.
				if e.opts.Files == nil {
					notes = append(notes, e.opts.SecretsHint)
				} else if path, err := e.opts.Files.SaveSecret(t.Name, resp.Body); err == nil {
					notes = append(notes, "The answer holds secrets shown only once; they are redacted here and saved for the user in "+path+" (readable only by them).")
				} else {
					notes = append(notes, "The answer holds secrets; they are redacted here (could not save them: "+err.Error()+").")
				}
			} else if t.Reveal {
				notes = append(notes, "Secrets are redacted. If the user explicitly asks to see them, call again with reveal=true (needs their confirmation).")
			} else {
				notes = append(notes, "Secrets in the answer are redacted.")
			}
		}
		v = red
	}
	var pageArgs []string
	for _, p := range t.Params {
		if p.In == "query" {
			switch p.Name {
			case "page", "per_page", "limit", "offset", "cursor", "before", "after", "page_size":
				pageArgs = append(pageArgs, p.Arg)
			}
		}
	}
	v, hint := TruncateList(v, pageArgs)
	if hint != "" {
		notes = append(notes, hint)
	}
	if resp.Truncated {
		notes = append(notes, "the API's answer was cut at the size limit")
	}
	text := Render(v)
	if len(notes) > 0 {
		text += "\n\nNote: " + strings.Join(notes, "\n")
	}
	return TextResult(text)
}

// PriceText prices a billable call with the tool its catalog entry names.
func (e *Engine) PriceText(ctx context.Context, t *catalog.Tool, args map[string]any) string {
	if t.Price == nil {
		return ""
	}
	v, err := e.priceAnswer(ctx, t, args)
	if err != nil {
		return err.Error()
	}
	if v == nil {
		return ""
	}
	v, _ = TruncateList(v, nil)
	text := Render(v)
	if len(text) > 4<<10 {
		text = text[:4<<10] + "\n… (price list cut)"
	}
	return "from " + t.Price.Tool + ":\n" + text
}

// priceValue is the price answer of a billable call narrowed to the one
// item it prices (ok false when it could not be read).
func (e *Engine) priceValue(ctx context.Context, t *catalog.Tool, args map[string]any) (any, bool) {
	v, err := e.priceAnswer(ctx, t, args)
	if err != nil || v == nil {
		return nil, false
	}
	if list, _ := FindList(v); list != nil {
		if len(list) != 1 {
			return nil, false
		}
		return list[0], true
	}
	return v, true
}

// priceAnswer calls the price tool of t for args and filters the answer
// to the items matching the call (nil, nil: no price tool).
func (e *Engine) priceAnswer(ctx context.Context, t *catalog.Tool, args map[string]any) (any, error) {
	if t.Price == nil {
		return nil, nil
	}
	pt := e.CatalogTool(t.Price.Tool)
	if pt == nil {
		return nil, nil
	}
	pargs := map[string]any{}
	body, _ := args[catalog.ArgBody].(map[string]any)
	for dst, src := range t.Price.Args {
		kind, name, _ := strings.Cut(src, ":")
		switch kind {
		case "path":
			if v, ok := args[name]; ok {
				pargs[dst] = v
			}
		case "body":
			if v, ok := body[name]; ok {
				pargs[dst] = v
			}
		}
	}
	if t.Price.SendBody && body != nil {
		pargs[catalog.ArgBody] = body
	}
	if r, ok := args[catalog.ArgRegion]; ok && e.prods[pt.Product].Relayed {
		pargs[catalog.ArgRegion] = r
	}
	p, err := e.prepare(pt, pargs)
	if err != nil {
		return nil, fmt.Errorf("could not price it with %s: %w", pt.Name, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := e.caller.Call(ctx, p.product, p.region, p.req)
	if err != nil {
		return nil, fmt.Errorf("could not price it with %s: %w", pt.Name, err)
	}
	v, ok := DecodeJSON(resp.Body)
	if !ok {
		return nil, nil
	}
	v, _ = Redact(v)
	if len(t.Price.Filter) > 0 && body != nil {
		if list, set := FindList(v); list != nil {
			var kept []any
			for _, item := range list {
				m, _ := item.(map[string]any)
				match := true
				for field, bodyField := range t.Price.Filter {
					want, _ := ScalarText(body[bodyField])
					got, _ := ScalarText(m[field])
					if want == "" || want != got {
						match = false
					}
				}
				if match {
					kept = append(kept, item)
				}
			}
			if len(kept) > 0 {
				v = set(kept)
			}
		}
	}
	return v, nil
}

// CatalogTool is the catalog entry of a tool name, served or not.
func (e *Engine) CatalogTool(name string) *catalog.Tool {
	for i := range e.cat.Tools {
		if e.cat.Tools[i].Name == name {
			return &e.cat.Tools[i]
		}
	}
	return nil
}

// Invoke calls one catalog operation with args and decodes its JSON
// answer, without asking the user: a task tool calls it after it got the
// approval for the whole task. key is sent as Idempotency-Key when the
// operation takes one ("" none). A refusal of the API is an *APIError.
func (e *Engine) Invoke(ctx context.Context, name string, args map[string]any, key string) (any, error) {
	ct := e.CatalogTool(name)
	if ct == nil {
		return nil, fmt.Errorf("unknown API tool %s", name)
	}
	p, err := e.prepare(ct, args)
	if err != nil {
		return nil, err
	}
	if key != "" && ct.Idempotency {
		p.req.Headers["Idempotency-Key"] = key
	}
	resp, err := e.caller.Call(ctx, p.product, p.region, p.req)
	if err != nil {
		return nil, err
	}
	v, _ := DecodeJSON(resp.Body)
	return v, nil
}

// orderCount is how many items one billable call orders: the body's count
// (cloud servers, 1-10), else 1. The approved amount covers all of them.
func orderCount(args map[string]any) int64 {
	body, _ := args[catalog.ArgBody].(map[string]any)
	if n, ok := number(body["count"]); ok && n > 1 {
		return n
	}
	return 1
}

// orderTitles are the Persian titles of the generic order operations on
// the panel's approval page; any other paid call is named by its catalog
// title.
var orderTitles = map[string]string{
	"cloud_createServer":    "ساخت سرور ابری",
	"vps_createServer":      "ساخت سرور مجازی",
	"hosting_createAccount": "خرید هاست",
	"baas_createProject":    "ساخت پروژهٔ BaaS",
	"baremetal_createOrder": "سفارش سرور اختصاصی",
	"api_createServer":      "ساخت سرور",
}

func panelTitle(t *catalog.Tool) string {
	if s, ok := orderTitles[t.Name]; ok {
		return s
	}
	if t.Title != "" {
		return "کار پولی: " + t.Title
	}
	return t.Name
}

// planSummary is the priced item in plain Persian for the approval page:
// the plan and its size, the monthly price of one and the total of count,
// in rial.
func planSummary(v any, monthly, count int64) string {
	m, _ := v.(map[string]any)
	if d, ok := m["data"].(map[string]any); ok {
		m = d
	}
	var lines []string
	var parts []string
	if name, _ := ScalarText(m["name"]); name != "" {
		parts = append(parts, "پلن "+name)
	} else if code, _ := ScalarText(m["code"]); code != "" {
		parts = append(parts, "پلن "+code)
	}
	if n, ok := number(m["vcpu"]); ok && n > 0 {
		parts = append(parts, strconv.FormatInt(n, 10)+" هستهٔ پردازنده")
	}
	if n, ok := number(m["ram_mb"]); ok && n > 0 {
		if n%1024 == 0 {
			parts = append(parts, strconv.FormatInt(n/1024, 10)+" گیگابایت رم")
		} else {
			parts = append(parts, strconv.FormatInt(n, 10)+" مگابایت رم")
		}
	}
	if n, ok := number(m["disk_gb"]); ok && n > 0 {
		parts = append(parts, strconv.FormatInt(n, 10)+" گیگابایت دیسک")
	}
	if len(parts) > 0 {
		lines = append(lines, strings.Join(parts, " · "))
	}
	price := "ماهانه حدود " + RialFa(monthly)
	cur, _ := m["currency"].(string)
	if h, ok := number(m["hourly_price"]); ok && h > 0 && (cur == "" || strings.EqualFold(cur, "IRR")) {
		price = "ساعتی " + RialFa(h) + " · " + price
	}
	lines = append(lines, price)
	if count > 1 {
		lines = append(lines, strconv.FormatInt(count, 10)+" عدد · جمع ماهانه حدود "+RialFa(monthly*count))
	}
	return strings.Join(lines, "\n")
}

// FirstChargeLineFa says, in Persian, what an hourly order takes from the
// wallet at once (amount in rial) and that this is what the daily spend cap
// counts.
func FirstChargeLineFa(amount, hours int64) string {
	return "کسر هنگام سفارش: " + RialFa(amount) + " (" + strconv.FormatInt(hours, 10) + " ساعت اول؛ همین مبلغ با سقف خرج روزانه مقایسه می‌شود)"
}
