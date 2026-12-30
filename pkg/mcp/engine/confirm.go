package engine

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

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// ConfirmTTL is how long a confirmation token stays valid.
const ConfirmTTL = 10 * time.Minute

// elicitTimeout bounds how long the server waits for the user's answer.
const elicitTimeout = 15 * time.Minute

// ConfirmStore keeps the confirmation tokens handed out: each is bound to
// one tool and the exact arguments it was issued for (their ArgsHash), and
// is redeemed once. The CLI keeps them in memory (NewMemoryConfirmStore);
// a remote server, whose calls may reach any replica, keeps them in a
// shared store.
type ConfirmStore interface {
	Issue(ctx context.Context, tool, hash string) (token string, expires time.Time, err error)
	// Redeem consumes token when it was issued for tool and hash and has not
	// expired.
	Redeem(ctx context.Context, token, tool, hash string) (bool, error)
}

// MemoryConfirmStore is a ConfirmStore for one process.
type MemoryConfirmStore struct {
	mu     sync.Mutex
	now    func() time.Time
	tokens map[string]pendingConfirm
}

type pendingConfirm struct {
	tool    string
	hash    string
	expires time.Time
}

// NewMemoryConfirmStore makes a MemoryConfirmStore; now is its clock (nil:
// time.Now).
func NewMemoryConfirmStore(now func() time.Time) *MemoryConfirmStore {
	if now == nil {
		now = time.Now
	}
	return &MemoryConfirmStore{now: now, tokens: map[string]pendingConfirm{}}
}

// Issue implements ConfirmStore.
func (c *MemoryConfirmStore) Issue(_ context.Context, tool, hash string) (string, time.Time, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}
	tok := "cfm_" + hex.EncodeToString(b)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for k, p := range c.tokens {
		if now.After(p.expires) {
			delete(c.tokens, k)
		}
	}
	exp := now.Add(ConfirmTTL)
	c.tokens[tok] = pendingConfirm{tool: tool, hash: hash, expires: exp}
	return tok, exp, nil
}

// Redeem implements ConfirmStore.
func (c *MemoryConfirmStore) Redeem(_ context.Context, tok, tool, hash string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.tokens[tok]
	if !ok {
		return false, nil
	}
	if p.tool != tool || p.hash != hash || c.now().After(p.expires) {
		if c.now().After(p.expires) {
			delete(c.tokens, tok)
		}
		return false, nil
	}
	delete(c.tokens, tok)
	return true, nil
}

// ArgsHash is the hash of a call's arguments without the confirmation
// token: the canonical JSON (sorted keys) hashed with SHA-256.
func ArgsHash(args map[string]any) string {
	clean := make(map[string]any, len(args))
	for k, v := range args {
		if k != catalog.ArgConfirmToken && k != catalog.ArgApprovalID {
			clean[k] = v
		}
	}
	b, _ := json.Marshal(clean) // map keys are sorted: canonical
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Confirmation is what the user is asked to approve.
type Confirmation struct {
	Tool        string
	Class       string
	Destructive bool
	Action      string // the exact action, e.g. "POST https://.../baas/v1/projects" + body
	Price       string // billable: what it costs, or why that is unknown
	Note        string
	// Tier is how the user approves it (the engine sets it from the
	// tool; a task tool may raise it).
	Tier Tier
	// Title and Summary describe it in plain words for a panel approval
	// (Persian for the Arianet panel). Amount is its exact price in Toman,
	// the unit of the approval wire only (backend-panel's approvals and
	// daily spend cap are in Toman); AmountRial is the same price in rial
	// as shown to the customer and the AI client (nil: Amount × 10).
	Title, Summary string
	Amount         *int64
	AmountRial     *int64
}

// amountRial is the price shown to people and AI clients, in rial.
func (c Confirmation) amountRial() int64 {
	if c.AmountRial != nil {
		return *c.AmountRial
	}
	if c.Amount != nil {
		return *c.Amount * 10
	}
	return 0
}

// Text is the confirmation as shown to the user.
func (c Confirmation) Text() string {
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
			b.WriteString(Indent(c.Price, "  "))
		}
	}
	if c.Note != "" {
		b.WriteString("\n\n" + c.Note)
	}
	return b.String()
}

// Approve asks the user to approve c. It returns (true, key, nil) when they
// did, key being an idempotency key for the approved call; otherwise a
// result to answer the tool call with (a confirmation request or a
// refusal). The session in ctx (WithSession) asks the user directly when
// it supports elicitation; otherwise a confirmation token is handed out.
func (e *Engine) Approve(ctx context.Context, c Confirmation, args map[string]any) (bool, string, *ToolResult) {
	switch c.Tier {
	case TierRun:
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		return true, IdempotencyKey(hex.EncodeToString(nonce)), nil
	case TierPanel:
		return e.approvePanel(ctx, c, args)
	}
	hash := ArgsHash(args)
	mode := e.opts.Confirm
	sess := sessionFrom(ctx)
	canElicit := sess != nil && sess.SupportsElicitation()
	useElicitation := mode == "elicitation" || (mode == "auto" && canElicit)
	if mode == "elicitation" && !canElicit {
		return false, "", ErrorResult("This MCP client does not support elicitation, so the action cannot be confirmed. " +
			"Restart the server with --confirm token (or auto).")
	}
	if useElicitation {
		ok, err := e.elicit(ctx, sess, c)
		if err != nil {
			return false, "", ErrorResult("Not done: the confirmation could not be shown (" + err.Error() + ").")
		}
		if !ok {
			return false, "", TextResult("Not done: the user did not approve the action.")
		}
		// A fresh key: the same order approved twice is two orders.
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		return true, IdempotencyKey(hex.EncodeToString(nonce)), nil
	}

	if tok, _ := args[catalog.ArgConfirmToken].(string); tok != "" {
		ok, err := e.confirm.Redeem(ctx, tok, c.Tool, hash)
		if err != nil {
			return false, "", ErrorResult("Not done: the confirmation could not be checked (" + err.Error() + ").")
		}
		if ok {
			return true, IdempotencyKey(tok), nil
		}
		return false, "", ErrorResult("The confirm_token is not valid for this call: it was already used, it expired, or the arguments " +
			"changed since it was issued. Call " + c.Tool + " again without confirm_token to get a new confirmation for the user.")
	}
	tok, exp, err := e.confirm.Issue(ctx, c.Tool, hash)
	if err != nil {
		return false, "", ErrorResult("Not done: no confirmation could be issued (" + err.Error() + ").")
	}
	text := "CONFIRMATION REQUIRED: nothing was done yet.\n" +
		"Show the user the text between the lines exactly and ask for an explicit yes. Do not approve it yourself.\n" +
		"────────\n" + c.Text() + "\n────────\n" +
		fmt.Sprintf("Only after the user says yes, call %s again with the same arguments plus \"confirm_token\": %q "+
			"(valid once, until %s). If they say no, do not call it again.", c.Tool, tok, exp.UTC().Format(time.RFC3339))
	res := TextResult(text)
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
func (e *Engine) elicit(ctx context.Context, sess Session, c Confirmation) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, elicitTimeout)
	defer cancel()
	title := "Approve this action"
	if c.Class == catalog.ClassBillable {
		title = "Approve this paid action"
	}
	raw, err := sess.Request(ctx, "elicitation/create", map[string]any{
		"message": "Arianet: " + c.Text(),
		"requestedSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"approve": map[string]any{
					"type":        "boolean",
					"title":       title,
					"description": e.opts.ApproveDescription,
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

// IdempotencyKey derives the Idempotency-Key of an approved call.
func IdempotencyKey(seed string) string {
	sum := sha256.Sum256([]byte("arianet-mcp:" + seed))
	return "mcp-" + hex.EncodeToString(sum[:16])
}

// Indent prefixes every line of s.
func Indent(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "\n")
}
