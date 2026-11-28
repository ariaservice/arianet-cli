package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/api"
	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
)

func generatedTool(ct *catalog.Tool) *tool {
	return &tool{
		name:        ct.Name,
		title:       ct.Title,
		description: ct.Description,
		schema:      ct.InputSchema,
		class:       ct.Class,
		destructive: ct.Destructive,
		gen:         ct,
		run: func(s *Server, ctx context.Context, args map[string]any) *ToolResult {
			return s.runGenerated(ctx, ct, args, false)
		},
	}
}

// prepared is a generated tool's request, built from its arguments.
type prepared struct {
	product catalog.Product
	region  string
	req     api.RawRequest
	body    any // the JSON body as sent, for showing it
	bodyLen int64
}

// prepare builds the request of a generated tool call.
func (s *Server) prepare(t *catalog.Tool, args map[string]any) (*prepared, error) {
	prod, ok := s.prods[t.Product]
	if !ok {
		return nil, fmt.Errorf("unknown product %s", t.Product)
	}
	known := map[string]bool{catalog.ArgConfirmToken: true}
	for _, p := range t.Params {
		known[p.Arg] = true
	}
	if t.Body != nil {
		known[catalog.ArgBody], known[catalog.ArgBodyFile] = true, true
	}
	if prod.Relayed {
		known[catalog.ArgRegion] = true
	}
	if t.Reveal {
		known[catalog.ArgReveal] = true
	}
	if t.Binary {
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
			str, err := scalarText(v)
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
					str, err := scalarText(item)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", prm.Arg, err)
					}
					q.Add(prm.Name, str)
				}
				continue
			}
			str, err := scalarText(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", prm.Arg, err)
			}
			q.Set(prm.Name, str)
		case "header":
			str, err := scalarText(v)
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
	p.req = api.RawRequest{Method: t.Method, Path: path, Query: q, Headers: headers, Agent: "mcp"}

	if t.Body != nil {
		if t.Body.Binary {
			file, _ := args[catalog.ArgBodyFile].(string)
			if file == "" {
				if t.Body.Required {
					return nil, fmt.Errorf("missing required argument %q", catalog.ArgBodyFile)
				}
			} else {
				fp := s.resolvePath(file)
				st, err := os.Stat(fp)
				if err != nil {
					return nil, err
				}
				if !st.Mode().IsRegular() {
					return nil, fmt.Errorf("%s is not a file", fp)
				}
				f, err := os.ReadFile(fp)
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
		if n, ok := asInt(args[catalog.ArgWaitSeconds]); ok && n > 0 {
			secs = min(n, 60)
		}
		p.req.StreamFor = time.Duration(secs) * time.Second
	}
	return p, nil
}

// scalarText is a parameter value as sent in a path, query or header.
func scalarText(v any) (string, error) {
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

func (s *Server) resolvePath(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if !filepath.IsAbs(p) && s.opts.Dir != "" {
		p = filepath.Join(s.opts.Dir, p)
	}
	return filepath.Clean(p)
}

// actionText is the exact call, for the user to approve.
func (s *Server) actionText(t *catalog.Tool, p *prepared) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s\n", t.Name, t.Title)
	u := strings.TrimRight(s.caller.BaseURL(), "/") + p.product.Prefix + p.req.Path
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
			shown, _ := redact(p.body)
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

// runGenerated performs one API operation. approved is true when the
// caller (deploy) already obtained the user's approval.
func (s *Server) runGenerated(ctx context.Context, t *catalog.Tool, args map[string]any, approved bool) *ToolResult {
	if t.Unsupported != "" {
		return errorResult(t.Name + " cannot run over MCP: " + t.Unsupported + ".")
	}
	p, err := s.prepare(t, args)
	if err != nil {
		return errorResult("Invalid arguments for " + t.Name + ": " + err.Error())
	}
	reveal, _ := args[catalog.ArgReveal].(bool)
	reveal = reveal && t.Reveal

	needsApproval := t.Class != catalog.ClassRead || reveal
	if needsApproval && !approved {
		c := confirmation{Tool: t.Name, Class: t.Class, Destructive: t.Destructive, Action: s.actionText(t, p)}
		if t.Class == catalog.ClassRead {
			c.Class = catalog.ClassWrite
		}
		if reveal {
			c.Note = "The answer will show a secret in this conversation."
		}
		if t.Class == catalog.ClassBillable {
			c.Price = s.priceText(ctx, t, args)
		}
		ok, key, res := s.approve(ctx, c, args)
		if !ok {
			return res
		}
		if t.Idempotency && key != "" {
			p.req.Headers["Idempotency-Key"] = key
		}
	}
	return s.execute(ctx, t, p, args, reveal)
}

func (s *Server) execute(ctx context.Context, t *catalog.Tool, p *prepared, args map[string]any, reveal bool) *ToolResult {
	resp, err := s.caller.Call(ctx, p.product, p.region, p.req)
	if err != nil {
		return apiErrorResult(t, err)
	}
	return s.formatAnswer(t, resp, args, reveal)
}

func apiErrorResult(t *catalog.Tool, err error) *ToolResult {
	var apiErr *api.APIError
	if !errors.As(err, &apiErr) {
		if errors.Is(err, context.Canceled) {
			return errorResult("Cancelled.")
		}
		return errorResult(t.Name + " failed: " + err.Error())
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s failed: HTTP %d %s: %s", t.Name, apiErr.Status, apiErr.Code, apiErr.Message)
	if apiErr.Reason != "" {
		b.WriteString(" (" + apiErr.Reason + ")")
	}
	switch strings.ToUpper(apiErr.Code) {
	case "INSUFFICIENT_SCOPE", "FORBIDDEN":
		if len(t.Scopes) > 0 {
			b.WriteString("\nThe API token needs the scope " + strings.Join(t.Scopes, " or ") + ". Create one at https://cloud.ariaservice.net/users/api-tokens")
		}
	case "UNAUTHORIZED":
		b.WriteString("\nThe API token is missing or invalid: run `arianet configure` (or set ARIANET_TOKEN) and restart the MCP server.")
	case "INSUFFICIENT_BALANCE":
		b.WriteString("\nThe wallet balance is too low: top up in the panel, then try again.")
	case "IDENTITY_NEEDED", "IDENTITY_HOLD":
		b.WriteString("\nThe account's identity must be verified at https://cloud.ariaservice.net first.")
	}
	if apiErr.RetryAfter > 0 {
		fmt.Fprintf(&b, "\nRetry after %d seconds.", apiErr.RetryAfter)
	}
	if len(apiErr.Body) > 0 {
		if v, ok := decodeJSON(apiErr.Body); ok {
			v, _ = redact(v)
			b.WriteString("\n" + capText(render(v)))
		}
	}
	return errorResult(b.String())
}

// formatAnswer shows an API answer: secrets redacted (or saved to a
// private file when a change returns them once), long lists cut with a
// pagination hint, files saved or described.
func (s *Server) formatAnswer(t *catalog.Tool, resp *api.RawResponse, args map[string]any, reveal bool) *ToolResult {
	ct := strings.ToLower(resp.ContentType)
	isJSON := strings.Contains(ct, "json") || ct == ""
	if !isJSON && !strings.HasPrefix(ct, "text/") || (t.Binary && !strings.Contains(ct, "json")) {
		if dest, _ := args[catalog.ArgSaveTo].(string); dest != "" {
			fp := s.resolvePath(dest)
			if _, err := os.Stat(fp); err == nil {
				return errorResult(fp + " exists already; choose another save_to path.")
			}
			if err := os.WriteFile(fp, resp.Body, 0o600); err != nil {
				return errorResult("Could not save the answer: " + err.Error())
			}
			return textResult(fmt.Sprintf("Saved %d bytes (%s) to %s.", len(resp.Body), resp.ContentType, fp))
		}
		return textResult(fmt.Sprintf("HTTP %d: a file of %d bytes (%s). Call again with save_to=<path> to save it.", resp.Status, len(resp.Body), resp.ContentType))
	}
	if t.Stream || strings.HasPrefix(ct, "text/event-stream") {
		text := string(resp.Body)
		if v, f := redactText(text); f {
			text = v
		}
		note := ""
		if resp.Truncated {
			note = "\n(stream closed after the wait; call again for later events)"
		}
		return textResult(capText(text) + note)
	}
	v, ok := decodeJSON(resp.Body)
	if !ok {
		if len(bytes.TrimSpace(resp.Body)) == 0 {
			return textResult(fmt.Sprintf("HTTP %d: done (no content).", resp.Status))
		}
		text, _ := redactText(string(resp.Body))
		return textResult(fmt.Sprintf("HTTP %d:\n%s", resp.Status, capText(text)))
	}

	var notes []string
	if !reveal {
		red, found := redact(v)
		if found {
			if t.Class != catalog.ClassRead && !t.Reveal {
				// Shown once by the API (a new key, a root password): keep it
				// for the user, out of the conversation.
				if path, err := s.saveSecret(t.Name, resp.Body); err == nil {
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
	v, hint := truncateList(v, pageArgs)
	if hint != "" {
		notes = append(notes, hint)
	}
	if resp.Truncated {
		notes = append(notes, "the API's answer was cut at the size limit")
	}
	text := render(v)
	if len(notes) > 0 {
		text += "\n\nNote: " + strings.Join(notes, "\n")
	}
	return textResult(text)
}

func redactText(s string) (string, bool) {
	if !connURL.MatchString(s) {
		return s, false
	}
	return connURL.ReplaceAllString(s, "${1}"+redacted+"${3}"), true
}

// saveSecret writes an answer with secrets to a file only the user can read.
func (s *Server) saveSecret(tool string, body []byte) (string, error) {
	if s.opts.SecretsDir == "" {
		return "", errors.New("no secrets directory")
	}
	if err := os.MkdirAll(s.opts.SecretsDir, 0o700); err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s.json", s.opts.Now().UTC().Format("20060102T150405Z"), tool)
	fp := filepath.Join(s.opts.SecretsDir, name)
	f, err := os.OpenFile(fp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if _, err := io.Copy(f, bytes.NewReader(body)); err != nil {
		return "", err
	}
	return fp, nil
}

// priceText prices a billable call with the tool its catalog entry names.
func (s *Server) priceText(ctx context.Context, t *catalog.Tool, args map[string]any) string {
	if t.Price == nil {
		return ""
	}
	pt := s.catalogTool(t.Price.Tool)
	if pt == nil {
		return ""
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
	if r, ok := args[catalog.ArgRegion]; ok && s.prods[pt.Product].Relayed {
		pargs[catalog.ArgRegion] = r
	}
	p, err := s.prepare(pt, pargs)
	if err != nil {
		return "could not price it with " + pt.Name + ": " + err.Error()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	resp, err := s.caller.Call(ctx, p.product, p.region, p.req)
	if err != nil {
		return "could not price it with " + pt.Name + ": " + err.Error()
	}
	v, ok := decodeJSON(resp.Body)
	if !ok {
		return ""
	}
	v, _ = redact(v)
	if len(t.Price.Filter) > 0 && body != nil {
		if list, set := findList(v); list != nil {
			var kept []any
			for _, item := range list {
				m, _ := item.(map[string]any)
				match := true
				for field, bodyField := range t.Price.Filter {
					want, _ := scalarText(body[bodyField])
					got, _ := scalarText(m[field])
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
	v, _ = truncateList(v, nil)
	text := render(v)
	if len(text) > 4<<10 {
		text = text[:4<<10] + "\n… (price list cut)"
	}
	return "from " + pt.Name + ":\n" + text
}

func (s *Server) catalogTool(name string) *catalog.Tool {
	for i := range s.cat.Tools {
		if s.cat.Tools[i].Name == name {
			return &s.cat.Tools[i]
		}
	}
	return nil
}
