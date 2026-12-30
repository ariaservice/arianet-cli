package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
)

// Tier is how a call that is not a plain read gets the user's approval.
type Tier int

const (
	// TierConfirm needs the user's explicit yes in the conversation: an
	// elicitation when the client supports it, else a confirmation token
	// bound to the exact arguments. It is the zero value: a confirmation
	// that names no tier is confirmed.
	TierConfirm Tier = iota
	// TierRun runs at once: the client's own tool approval (its UI asks
	// before any tool that is not read-only) is the user's yes.
	TierRun
	// TierPanel needs the user's approval out of band, in the Arianet
	// panel, where the exact action and price are shown (Options.Panel).
	TierPanel
)

// TierFunc decides the tier of a tool that is not a read. Nil (the CLI's
// default) confirms every one.
type TierFunc func(t *Tool) Tier

// PanelRequest is what the user is asked to approve in the panel.
type PanelRequest struct {
	Tool     string
	ArgsHash string
	// Title and Summary are plain-language (the panel shows them first);
	// Action is the exact technical action.
	Title, Summary, Action string
	// Amount is the price in Toman (nil: unknown, which a panel approval
	// does not accept); PriceText is how it was read. Toman here is the
	// unit of the approval wire only (backend-panel OAuthServer stores the
	// approval and compares the daily spend cap in Toman): everything a
	// customer or an AI client reads is in rial.
	Amount    *int64
	PriceText string
	// Billable is true for a purchase (the connection must be allowed to
	// buy); false for an irreversible action that costs nothing.
	Billable bool
}

// PanelApproval is the state of one approval.
type PanelApproval struct {
	ID     string
	Status string // pending, approved, denied, expired, consumed
	URL    string
	// Amount is the approved price in Toman (the approval wire's unit, by
	// backend contract; never shown as is).
	Amount    *int64
	ExpiresAt time.Time
}

// Approval states.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
	ApprovalConsumed = "consumed"
)

// PanelRefusal is a refusal of the approval service, with a stable code
// (purchases_not_allowed, price_required, daily_spend_cap_exceeded,
// too_many_pending, not_found, mismatch, not_approved, invalid_token).
type PanelRefusal struct {
	Code    string
	Message string
	// Status is the approval's state for not_approved / mismatch.
	Status string
}

func (r *PanelRefusal) Error() string { return r.Message }

// PanelApprovals files and redeems out-of-band approvals. Every method
// acts for the connection of the request in ctx.
type PanelApprovals interface {
	Request(ctx context.Context, r PanelRequest) (*PanelApproval, error)
	Status(ctx context.Context, id string) (*PanelApproval, error)
	// Consume takes an approved approval for exactly tool and argsHash,
	// once.
	Consume(ctx context.Context, id, tool, argsHash string) (*PanelApproval, error)
}

// URLElicitor is a Session that can also send the user to a URL
// (elicitation mode "url", MCP 2025-11-25).
type URLElicitor interface {
	SupportsURLElicitation() bool
}

// Notifier is a Session that can send notifications on the request's
// stream (progress while the user approves).
type Notifier interface {
	Notify(ctx context.Context, method string, params any) error
}

// panelPollInterval is how often an approval is read while the user is
// being waited for.
var panelPollInterval = 3 * time.Second

// panelWait bounds how long one tool call waits for the panel decision.
var panelWait = 90 * time.Second

// tier is t's tier under the options.
func (e *Engine) tier(t *Tool) Tier {
	if t.Class == catalog.ClassRead {
		return TierRun
	}
	if e.opts.Tiers == nil {
		return TierConfirm
	}
	return e.opts.Tiers(t)
}

// TierOf is the tier of a served or catalog tool name (TierConfirm when
// unknown).
func (e *Engine) TierOf(name string) Tier {
	if t := e.tools[name]; t != nil {
		return e.tier(t)
	}
	if ct := e.CatalogTool(name); ct != nil {
		return e.tier(&Tool{Name: ct.Name, Class: ct.Class, Destructive: ct.Destructive, Product: ct.Product, Scopes: ct.Scopes, Gen: ct})
	}
	return TierConfirm
}

// PanelPrice is PanelPriceRial in whole Toman, rounded up: the amount the
// approval wire carries (amount_toman; the backend's daily spend cap is
// stored and compared in Toman). Never show it: customers and AI clients
// read rial (PanelPriceRial).
func PanelPrice(v any) (int64, bool) {
	n, ok := PanelPriceRial(v)
	if !ok {
		return 0, false
	}
	return ceilDiv(n, 10), true
}

// PanelPriceRial reads an exact price in rial from a price answer: the
// monthly price of the IRR (rial) entry, or a plain amount in rial (IRR)
// or Toman (IRT, TOMAN: times 10). ok is false when no single price could
// be found.
func PanelPriceRial(v any) (int64, bool) {
	switch t := v.(type) {
	case map[string]any:
		if d, ok := t["data"]; ok {
			return PanelPriceRial(d)
		}
		if prices, ok := t["prices"].([]any); ok {
			for _, p := range prices {
				m, _ := p.(map[string]any)
				code, _ := m["code"].(string)
				if strings.EqualFold(code, "IRR") {
					if n, ok := number(m["monthly"]); ok {
						return n, true
					}
				}
			}
			return 0, false
		}
		// price_monthly (vps, baas plans) or monthly_price (cloud plans).
		for _, key := range []string{"price_monthly", "monthly_price"} {
			n, ok := number(t[key])
			if !ok {
				continue
			}
			cur, _ := t["currency"].(string)
			switch strings.ToUpper(cur) {
			case "IRR", "":
				return n, true
			case "IRT", "TOMAN":
				return n * 10, true
			}
			return 0, false
		}
		if t["free"] == true {
			return 0, true
		}
	}
	return 0, false
}

// BillingView turns a plan that lists its prices per billing mode
// (vps-service: billing: [{mode, price: {amount, currency, unit},
// minimum_hours}]) into the shape PanelPrice and FirstCharge read, for the
// order's billing mode: prices [{code IRR, monthly, hourly}] and, for an
// hourly order, cycle hourly with minimum_usage_hours
// (arianet-infra-tasks#1690). Any other value, a mode the plan does not
// sell, or a price not in rials comes back unchanged.
func BillingView(v any, mode string) any {
	m, _ := v.(map[string]any)
	if d, isMap := m["data"].(map[string]any); isMap {
		m = d
	}
	billing, _ := m["billing"].([]any)
	if len(billing) == 0 {
		return v
	}
	rial := func(mode string) (float64, int64, bool) {
		for _, b := range billing {
			bm, _ := b.(map[string]any)
			if got, _ := bm["mode"].(string); !strings.EqualFold(got, mode) {
				continue
			}
			price, _ := bm["price"].(map[string]any)
			if cur, _ := price["currency"].(string); !strings.EqualFold(cur, "IRR") {
				return 0, 0, false
			}
			amount, ok := rialAmount(price["amount"])
			if !ok || amount <= 0 {
				return 0, 0, false
			}
			hours, _ := number(bm["minimum_hours"])
			return amount, hours, true
		}
		return 0, 0, false
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" && len(billing) == 1 {
		bm, _ := billing[0].(map[string]any)
		mode, _ = bm["mode"].(string)
		mode = strings.ToLower(mode)
	}
	out := make(map[string]any, len(m)+3)
	for k, val := range m {
		if k != "billing" {
			out[k] = val
		}
	}
	switch mode {
	case "monthly":
		monthly, _, ok := rial("monthly")
		if !ok {
			return v
		}
		out["prices"] = []any{map[string]any{"code": "IRR", "monthly": monthly}}
	case "hourly":
		hourly, hours, ok := rial("hourly")
		if !ok {
			return v
		}
		// About a month of hours when the plan has no monthly price.
		monthly, _, ok := rial("monthly")
		if !ok {
			monthly = hourly * 730
		}
		out["prices"] = []any{map[string]any{"code": "IRR", "monthly": monthly, "hourly": hourly}}
		out["cycle"] = "hourly"
		if hours < 1 {
			hours = 1
		}
		out["minimum_usage_hours"] = float64(hours)
	default:
		return v
	}
	return out
}

// FirstCharge is FirstChargeRial in whole Toman, rounded up: the amount
// the approval wire carries and an AI connection's daily spend cap is
// compared with (arianet-infra-tasks#1663; the backend counts the cap in
// Toman). Never show it: customers and AI clients read rial.
func FirstCharge(v any) (charge int64, hours int64, ok bool) {
	rial, hours, ok := FirstChargeRial(v)
	if !ok {
		return 0, 0, false
	}
	return ceilDiv(rial, 10), hours, true
}

// FirstChargeRial reads what ordering an hourly server plan takes from the
// wallet at once, in rial: the IRR hourly price times the plan's
// minimum_usage_hours (the core's Plan::calculateRequiredBalance). ok is
// false for a monthly plan, or when the answer does not carry the hours or
// an hourly rial price, and the caller keeps the monthly price.
func FirstChargeRial(v any) (charge int64, hours int64, ok bool) {
	m, _ := v.(map[string]any)
	if d, isMap := m["data"].(map[string]any); isMap {
		m = d
	}
	if m == nil {
		return 0, 0, false
	}
	if cycle, _ := m["cycle"].(string); !strings.EqualFold(cycle, "hourly") {
		return 0, 0, false
	}
	hours, ok = number(m["minimum_usage_hours"])
	if !ok || hours < 1 {
		return 0, 0, false
	}
	prices, _ := m["prices"].([]any)
	for _, p := range prices {
		pm, _ := p.(map[string]any)
		if code, _ := pm["code"].(string); !strings.EqualFold(code, "IRR") {
			continue
		}
		hourly, ok := rialAmount(pm["hourly"])
		if !ok || hourly <= 0 {
			return 0, 0, false
		}
		return int64(math.Ceil(hourly * float64(hours))), hours, true
	}
	return 0, 0, false
}

// rialAmount reads a rial price as written by the API ("60,313", 60313).
func rialAmount(v any) (float64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case float64:
		return t, true
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(t), ",", "")
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		return f, err == nil
	}
	return 0, false
}

func ceilDiv(n, d int64) int64 { return (n + d - 1) / d }

// number reads 12,345 / "12345" / 12345 as an integer (rounded up).
func number(v any) (int64, bool) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return 0, false
		}
		return int64(f + 0.999999), true
	case float64:
		return int64(t + 0.999999), true
	case string:
		s := strings.ReplaceAll(strings.TrimSpace(t), ",", "")
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		return int64(f + 0.999999), true
	}
	return 0, false
}

// FormatRial is a rial amount with thousands separators and the unit, for
// English text an AI client reads.
func FormatRial(n int64) string { return groupDigits(n) + " rial" }

// RialFa is a rial amount with thousands separators and the Persian unit,
// for text the customer reads in the panel.
func RialFa(n int64) string { return groupDigits(n) + " ریال" }

func groupDigits(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// approvePanel is Approve for TierPanel: the first call files an
// approval and answers its link (and, when the client can, opens it and
// waits); a call with approval_id redeems it once, for exactly these
// arguments.
func (e *Engine) approvePanel(ctx context.Context, c Confirmation, args map[string]any) (bool, string, *ToolResult) {
	panel := e.opts.Panel
	if panel == nil {
		return false, "", ErrorResult("Not done: this action needs the user's approval in the Arianet panel, which this server cannot ask for.")
	}
	hash := ArgsHash(args)

	if id, _ := args[catalog.ArgApprovalID].(string); id != "" {
		return e.redeemPanel(ctx, c, id, hash, true)
	}

	if c.Amount == nil && c.Class != catalog.ClassBillable {
		zero := int64(0)
		c.Amount = &zero
	}
	if c.Amount == nil {
		return false, "", ErrorResult("Not done: " + c.Tool + " costs money and its exact price could not be read, so it cannot be approved here. " +
			"The user can do it in the Arianet panel (https://panel.ariaservice.net), or use a task tool that prices it.")
	}
	title, summary := c.Title, c.Summary
	if title == "" {
		title = c.Tool
	}
	if summary == "" {
		summary = "دستیار هوش مصنوعی می‌خواهد کار «" + c.Tool + "» را روی حساب شما انجام دهد."
	}
	// A purchase needs a connection that may buy; a paid-class action whose
	// exact price is 0 (a free plan) costs nothing, so it is filed like an
	// irreversible free action, without that permission.
	billable := c.Class == catalog.ClassBillable && *c.Amount > 0
	ap, err := panel.Request(ctx, PanelRequest{Tool: c.Tool, ArgsHash: hash, Title: title, Summary: summary, Action: c.Text(), Amount: c.Amount, PriceText: c.Price, Billable: billable})
	if err != nil {
		return false, "", panelError(err)
	}

	sess := sessionFrom(ctx)
	if u, ok := sess.(URLElicitor); ok && sess.SupportsElicitation() && u.SupportsURLElicitation() {
		if accepted := e.elicitURL(ctx, sess, ap, c); accepted {
			if ok, key, res := e.waitPanel(ctx, c, ap.ID, hash); ok || res != nil {
				return ok, key, res
			}
		}
	}

	text := "APPROVAL REQUIRED IN THE ARIANET PANEL: nothing was done yet.\n" +
		"This action costs money or cannot be undone, so only the user can approve it, in the Arianet panel (not in this chat).\n" +
		"Answer the user in their own language.\n" +
		"Give the user this link and ask them to open it, check the action and the price, and approve or deny it:\n" +
		ap.URL + "\n────────\n" + c.Text() + "\n────────\n" +
		fmt.Sprintf("After the user says they approved it, call %s again with exactly the same arguments plus \"approval_id\": %q. "+
			"The approval runs this exact action once and expires at %s. If they deny it, do not call it again.",
			c.Tool, ap.ID, ap.ExpiresAt.UTC().Format(time.RFC3339))
	res := TextResult(text)
	res.StructuredContent = map[string]any{
		"approval_required": true,
		"approval_id":       ap.ID,
		"approval_url":      ap.URL,
		"tool":              c.Tool,
		"amount_rial":       c.amountRial(),
		"expires_at":        ap.ExpiresAt.UTC().Format(time.RFC3339),
	}
	return false, "", res
}

// redeemPanel consumes approval id; when it is still pending and wait is
// set, it waits for the user's decision first.
func (e *Engine) redeemPanel(ctx context.Context, c Confirmation, id, hash string, wait bool) (bool, string, *ToolResult) {
	ap, err := e.opts.Panel.Consume(ctx, id, c.Tool, hash)
	if err == nil {
		return true, IdempotencyKey("approval:" + ap.ID), nil
	}
	var r *PanelRefusal
	if errors.As(err, &r) && r.Code == "not_approved" && r.Status == ApprovalPending && wait {
		if ok, key, res := e.waitPanel(ctx, c, id, hash); ok || res != nil {
			return ok, key, res
		}
		return false, "", TextResult("Not done yet: the user has not decided approval " + id + " in the Arianet panel. " +
			"Ask them to open the link, then call " + c.Tool + " again with the same arguments and approval_id.")
	}
	return false, "", panelError(err)
}

// waitPanel waits (bounded) for the user's decision of approval id and
// consumes it when approved. (false, "", nil) means still pending.
func (e *Engine) waitPanel(ctx context.Context, c Confirmation, id, hash string) (bool, string, *ToolResult) {
	ctx, cancel := context.WithTimeout(ctx, panelWait)
	defer cancel()
	sess := sessionFrom(ctx)
	n, _ := sess.(Notifier)
	tick := time.NewTicker(panelPollInterval)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return false, "", nil
		case <-tick.C:
		}
		ap, err := e.opts.Panel.Status(ctx, id)
		if err != nil {
			if ctx.Err() != nil {
				return false, "", nil
			}
			return false, "", panelError(err)
		}
		switch ap.Status {
		case ApprovalApproved:
			return e.redeemPanel(ctx, c, id, hash, false)
		case ApprovalDenied:
			return false, "", TextResult("Not done: the user denied the action in the Arianet panel.")
		case ApprovalExpired, ApprovalConsumed:
			return false, "", ErrorResult("Not done: approval " + id + " is " + ap.Status + ". Call " + c.Tool + " again without approval_id for a new one.")
		}
		if n != nil {
			_ = n.Notify(ctx, "notifications/message", map[string]any{"level": "info", "logger": "arianet",
				"data": fmt.Sprintf("Waiting for the user's approval in the Arianet panel (%ds)…", (i+1)*int(panelPollInterval/time.Second))})
		}
	}
}

// elicitURL sends the user to the approval page (URL-mode elicitation);
// true when they accepted to open it.
func (e *Engine) elicitURL(ctx context.Context, sess Session, ap *PanelApproval, c Confirmation) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	raw, err := sess.Request(ctx, "elicitation/create", map[string]any{
		"mode":          "url",
		"elicitationId": ap.ID,
		"url":           ap.URL,
		"message":       "Arianet: approve this action in the Arianet panel — " + c.Title,
	})
	if err != nil {
		return false
	}
	var res struct {
		Action string `json:"action"`
	}
	return json.Unmarshal(raw, &res) == nil && res.Action == "accept"
}

func panelError(err error) *ToolResult {
	var r *PanelRefusal
	if !errors.As(err, &r) {
		return ErrorResult("Not done: the approval could not be filed or checked (" + err.Error() + ").")
	}
	switch r.Code {
	case "purchases_not_allowed":
		return ErrorResult("Not done: this AI connection may not order or pay. The user can reconnect Arianet with «اجازهٔ سفارش و پرداخت» on, or do it in the Arianet panel.")
	case "daily_spend_cap_exceeded":
		return ErrorResult("Not done: this would pass the connection's daily spend cap. The user can do it in the Arianet panel, or try again tomorrow (Tehran time).")
	case "price_required":
		return ErrorResult("Not done: the exact price could not be read; the user can do it in the Arianet panel.")
	case "too_many_pending":
		return ErrorResult("Not done: too many approvals are waiting for the user; ask them to decide those in the Arianet panel first.")
	case "mismatch":
		return ErrorResult("Not done: that approval was given for other arguments. Call the tool again without approval_id for a new approval.")
	case "not_found":
		return ErrorResult("Not done: no such approval for this connection. Call the tool again without approval_id for a new approval.")
	case "not_approved":
		switch r.Status {
		case ApprovalDenied:
			return TextResult("Not done: the user denied the action in the Arianet panel.")
		case ApprovalConsumed:
			return ErrorResult("Not done: that approval was used already; each approval runs its action once. Call again without approval_id for a new one.")
		case ApprovalExpired:
			return ErrorResult("Not done: the approval expired. Call the tool again without approval_id for a new one.")
		}
	case "invalid_token":
		return ErrorResult("The AI connection is no longer valid: the user has to reconnect Arianet in the AI client.")
	}
	return ErrorResult("Not done: " + r.Message)
}
