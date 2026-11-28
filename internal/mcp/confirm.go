package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ariaservice/arianet-cli/internal/mcp/catalog"
)

// confirmTTL is how long a confirmation token stays valid.
const confirmTTL = 10 * time.Minute

// elicitTimeout bounds how long the server waits for the user's answer.
const elicitTimeout = 15 * time.Minute

// confirmStore keeps the confirmation tokens handed out: each is bound to
// one tool and the exact arguments it was issued for, and is used once.
type confirmStore struct {
	mu     sync.Mutex
	now    func() time.Time
	tokens map[string]pendingConfirm
}

type pendingConfirm struct {
	tool    string
	hash    string
	expires time.Time
}

func newConfirmStore(now func() time.Time) *confirmStore {
	return &confirmStore{now: now, tokens: map[string]pendingConfirm{}}
}

func (c *confirmStore) issue(tool, hash string) (string, time.Time) {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	tok := "cfm_" + hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, p := range c.tokens {
		if now.After(p.expires) {
			delete(c.tokens, k)
		}
	}
	exp := now.Add(confirmTTL)
	c.tokens[tok] = pendingConfirm{tool: tool, hash: hash, expires: exp}
	return tok, exp
}

// redeem consumes tok when it was issued for tool and these arguments.
func (c *confirmStore) redeem(tok, tool, hash string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.tokens[tok]
	if !ok {
		return false
	}
	if p.tool != tool || p.hash != hash || c.now().After(p.expires) {
		if c.now().After(p.expires) {
			delete(c.tokens, tok)
		}
		return false
	}
	delete(c.tokens, tok)
	return true
}

// argsHash is the hash of the arguments without the confirmation token.
func argsHash(args map[string]any) string {
	clean := make(map[string]any, len(args))
	for k, v := range args {
		if k != catalog.ArgConfirmToken {
			clean[k] = v
		}
	}
	b, _ := json.Marshal(clean) // map keys are sorted: canonical
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// confirmation is what the user is asked to approve.
type confirmation struct {
	Tool        string
	Class       string
	Destructive bool
	Action      string // the exact action, e.g. "POST https://.../baas/v1/projects" + body
	Price       string // billable: what it costs, or why that is unknown
	Note        string
}

func (c confirmation) text() string {
	var b strings.Builder
	switch c.Class {
	case catalog.ClassBillable:
		b.WriteString("This action COSTS MONEY")
		if c.Destructive {
			b.WriteString(" and cannot be undone")
		}
		b.WriteString(".\n")
	case catalog.ClassDestructive:
		b.WriteString("This action is DESTRUCTIVE: it removes, replaces or resets something and may not be undoable.\n")
	default:
		b.WriteString("This action changes your Arianet account.\n")
	}
	b.WriteString("\n")
	b.WriteString(c.Action)
	if c.Class == catalog.ClassBillable {
		b.WriteString("\n\nPrice:\n")
		if strings.TrimSpace(c.Price) == "" {
			b.WriteString("  unknown: this API has no price endpoint for it; check the price in the panel before approving.")
		} else {
			b.WriteString(indent(c.Price, "  "))
		}
	}
	if c.Note != "" {
		b.WriteString("\n\n" + c.Note)
	}
	return b.String()
}

// approve asks the user to approve c. It returns (true, key, nil) when they
// did, key being an idempotency key for the approved call; otherwise a
// result to answer the tool call with (a confirmation request or a refusal).
func (s *Server) approve(ctx context.Context, c confirmation, args map[string]any) (bool, string, *ToolResult) {
	hash := argsHash(args)
	mode := s.opts.Confirm
	useElicitation := mode == "elicitation" || (mode == "auto" && s.supportsElicitation())
	if mode == "elicitation" && !s.supportsElicitation() {
		return false, "", errorResult("This MCP client does not support elicitation, so the action cannot be confirmed. " +
			"Restart the server with --confirm token (or auto).")
	}
	if useElicitation {
		ok, err := s.elicit(ctx, c)
		if err != nil {
			return false, "", errorResult("Not done: the confirmation could not be shown (" + err.Error() + ").")
		}
		if !ok {
			return false, "", textResult("Not done: the user did not approve the action.")
		}
		// A fresh key: the same order approved twice is two orders.
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		return true, idempotencyKey(hex.EncodeToString(nonce)), nil
	}

	if tok, _ := args[catalog.ArgConfirmToken].(string); tok != "" {
		if s.confirm.redeem(tok, c.Tool, hash) {
			return true, idempotencyKey(tok), nil
		}
		return false, "", errorResult("The confirm_token is not valid for this call: it was already used, it expired, or the arguments " +
			"changed since it was issued. Call " + c.Tool + " again without confirm_token to get a new confirmation for the user.")
	}
	tok, exp := s.confirm.issue(c.Tool, hash)
	text := "CONFIRMATION REQUIRED: nothing was done yet.\n" +
		"Show the user the text between the lines exactly and ask for an explicit yes. Do not approve it yourself.\n" +
		"────────\n" + c.text() + "\n────────\n" +
		fmt.Sprintf("Only after the user says yes, call %s again with the same arguments plus \"confirm_token\": %q "+
			"(valid once, until %s). If they say no, do not call it again.", c.Tool, tok, exp.UTC().Format(time.RFC3339))
	res := textResult(text)
	res.StructuredContent = map[string]any{
		"confirmation_required": true,
		"tool":                  c.Tool,
		"class":                 c.Class,
		"action":                c.Action,
		"price":                 c.Price,
		"confirm_token":         tok,
		"expires_at":            exp.UTC().Format(time.RFC3339),
	}
	return false, "", res
}

// elicit asks the user through the client (MCP elicitation/create).
func (s *Server) elicit(ctx context.Context, c confirmation) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, elicitTimeout)
	defer cancel()
	title := "Approve this action"
	if c.Class == catalog.ClassBillable {
		title = "Approve this paid action"
	}
	raw, err := s.ask(ctx, "elicitation/create", map[string]any{
		"message": "Arianet: " + c.text(),
		"requestedSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"approve": map[string]any{
					"type":        "boolean",
					"title":       title,
					"description": "Yes runs exactly the action above with your API token.",
					"default":     false,
				},
			},
			"required": []string{"approve"},
		},
	})
	if err != nil {
		return false, err
	}
	var res struct {
		Action  string         `json:"action"`
		Content map[string]any `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return false, fmt.Errorf("unreadable answer: %w", err)
	}
	if res.Action != "accept" {
		return false, nil
	}
	ok, _ := res.Content["approve"].(bool)
	return ok, nil
}

func idempotencyKey(seed string) string {
	sum := sha256.Sum256([]byte("arianet-mcp:" + seed))
	return "mcp-" + hex.EncodeToString(sum[:16])
}

func indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
