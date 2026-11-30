package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// The billing tools answer what customers ask about money - what did each of
// my services cost, why did my balance run out, what is this invoice for -
// from the read-only billing API (/api/v1/billing/*, arianet-infra-tasks#1447).
// They never change anything. Amounts are shown in Toman (rial / 10), like the
// panel.

const (
	billingUsageTool        = "api_getBillingUsage"
	billingTransactionsTool = "api_listBillingTransactions"
	billingInvoiceTool      = "api_getBillingInvoice"
)

// BillingPanelURL is where the user reads the same figures in the panel.
const BillingPanelURL = PanelURL + "/users/billing"

var periodProp = map[string]any{
	"type": "string",
	"enum": []string{"today", "yesterday", "last_7_days", "last_30_days", "this_month", "last_month"},
	"description": "The period (Tehran time; months are Solar Hijri months, the billing cycle). Default last_30_days. " +
		"from/to override it.",
}

var fromProp = map[string]any{"type": "string", "description": "Start: YYYY-MM-DD (a whole Tehran day) or an ISO 8601 instant."}

var toProp = map[string]any{"type": "string", "description": "End, inclusive: YYYY-MM-DD or an ISO 8601 instant. Default now."}

func billingTools(e *engine.Engine) []*engine.Tool {
	return []*engine.Tool{billingSummary(e), explainCharges(e), explainInvoice(e), listTransactions(e)}
}

// ─── billing_summary ────────────────────────────────────────────────────────

func billingSummary(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, billingUsageTool)
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "billing_summary",
		Title: "Billing summary: balance, spend and runway",
		Description: "Start here for any question about money (bills, charges, balance, \"why did my balance run out\"). The wallet balance, " +
			"what was spent in the period (hourly usage, one-off charges, traffic overage, credits), the top services by cost, the daily " +
			"burn rate of the last 24 hours and how many days the balance lasts at that rate, the period's top-ups, upcoming renewals " +
			"and concrete savings hints (powered-off or suspended servers still billed, traffic overage). Amounts in Toman. Read-only.",
		Schema:  schema(map[string]any{"period": periodProp, "from": fromProp, "to": toProp}),
		Class:   catalog.ClassRead,
		Product: catalog.LegacyKey,
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			p, err := resolvePeriod(args, time.Now())
			if err != nil {
				return engine.ErrorResult(err.Error())
			}
			usage, err := e.Invoke(ctx, billingUsageTool, p.query(map[string]any{"group_by": "service"}), "")
			if err != nil {
				return failed(e, "billing_summary", err)
			}
			u := asMap(dig(usage, "data"))
			groups := asList(u["groups"])
			net := num(dig(u, "totals.net"))

			top := []map[string]any{}
			for i, g := range groups {
				if i == 5 {
					break
				}
				gm := asMap(g)
				share := 0.0
				if net > 0 {
					share = math.Round(num(gm["total"])/net*1000) / 10
				}
				top = append(top, compact(map[string]any{
					"name": gm["name"], "service_id": gm["service_id"], "kind": gm["kind_label"], "status": gm["status"],
					"deleted": gm["is_deleted"], "total_toman": tomanOf(gm["total"]), "share_percent": share,
					"hourly_toman": tomanOf(dig(gm, "by_class.hourly")), "one_off_toman": tomanOf(dig(gm, "by_class.one_off")),
					"traffic_toman": tomanOf(dig(gm, "by_class.traffic")), "hours": gm["hours"], "traffic_gb": gm["traffic_gb"],
				}))
			}

			runway := asMap(u["runway"])
			burn := map[string]any{
				"daily_burn_toman":      tomanOf(runway["daily_burn"]),
				"days_left":             runway["days_left"],
				"explanation":           "Metered charges of the last 24 hours (hourly usage and traffic; one-off charges such as renewals are not a daily burn).",
				"average_per_day_toman": tomanOf(dig(u, "totals.average_per_day")),
			}
			if runway["days_left"] != nil {
				d := num(runway["days_left"])
				runsOut := time.Now().Add(time.Duration(d * 24 * float64(time.Hour)))
				burn["runs_out_around"] = runsOut.In(Tehran).Format("2006-01-02")
				burn["runs_out_around_jalali"] = jalaliDate(runsOut)
			}

			out := map[string]any{
				"period":        p.describe(),
				"balance_toman": tomanOf(runway["balance"]),
				"spend": map[string]any{
					"net_toman":     tomanOf(dig(u, "totals.net")),
					"charges_toman": tomanOf(dig(u, "totals.charges")),
					"credits_toman": tomanOf(dig(u, "totals.credits")),
					"hourly_toman":  tomanOf(dig(u, "totals.by_class.hourly")),
					"one_off_toman": tomanOf(dig(u, "totals.by_class.one_off")),
					"traffic_toman": tomanOf(dig(u, "totals.by_class.traffic")),
				},
				"burn_rate":       burn,
				"wallet":          walletSummary(asMap(u["wallet"])),
				"services_billed": u["groups_total"],
				"top_services":    top,
			}
			if c := digStr(u, "currency.code"); c != "" && c != "IRR" {
				out["currency_note"] = "This account's amounts are in " + c + ", not rial: the *_toman fields hold the amount in " + c + "."
			}

			var notReadable []string
			renewals, skipped := upcomingRenewals(ctx, e, 30)
			notReadable = append(notReadable, skipped...)
			if len(renewals) > 0 {
				out["upcoming_renewals"] = renewals
			}
			power, skipped := serverPowerStates(ctx, e)
			notReadable = append(notReadable, skipped...)
			if hints := savingsHints(groups, power); len(hints) > 0 {
				out["savings_hints"] = hints
			}
			if len(notReadable) > 0 {
				sort.Strings(notReadable)
				out["not_readable_with_this_connection"] = notReadable
			}
			return engine.JSONResult(out, "Amounts are in Toman (rial ÷ 10). Every charge of a service: explain_charges {service}; one invoice "+
				"line by line: explain_invoice {invoice}; the wallet's movements: list_transactions. Suggest savings, but change nothing "+
				"without the user's explicit request. Panel: "+BillingPanelURL)
		},
	}
}

func walletSummary(w map[string]any) map[string]any {
	return compact(map[string]any{
		"top_ups_toman":           tomanOf(dig(w, "top_ups.amount")),
		"top_up_count":            dig(w, "top_ups.count"),
		"credits_toman":           tomanOf(dig(w, "credits.amount")),
		"refunds_to_bank_toman":   tomanOf(dig(w, "refunds_to_bank.amount")),
		"other_debits_toman":      tomanOf(dig(w, "other_debits.amount")),
		"month_end_invoice_count": dig(w, "invoice_payments.count"),
	})
}

// upcomingRenewals are the hosting accounts and bare-metal servers renewing
// within days, read from each product's API when the connection may.
func upcomingRenewals(ctx context.Context, e *engine.Engine, days int) ([]map[string]any, []string) {
	var out []map[string]any
	var skipped []string
	limit := time.Now().Add(time.Duration(days) * 24 * time.Hour)
	add := func(product, name, id, at string, extra map[string]any) {
		t, err := time.Parse(time.RFC3339, at)
		if err != nil || t.After(limit) {
			return
		}
		r := map[string]any{"product": product, "name": name, "id": id, "date": t.In(Tehran).Format("2006-01-02"), "date_jalali": jalaliDate(t)}
		for k, v := range extra {
			r[k] = v
		}
		out = append(out, compact(r))
	}
	if e.CatalogTool("hosting_listAccounts") != nil {
		if v, err := e.Invoke(ctx, "hosting_listAccounts", map[string]any{}, ""); err == nil {
			for _, a := range list(v) {
				add("hosting", digStr(a, "domain"), digStr(a, "id"), digStr(a, "renews_at"), map[string]any{"auto_renew": dig(a, "auto_renew"), "term": dig(a, "term")})
			}
		} else if forbidden(err) {
			skipped = append(skipped, "hosting renewals")
		}
	}
	if e.CatalogTool("baremetal_listServers") != nil {
		if v, err := e.Invoke(ctx, "baremetal_listServers", map[string]any{}, ""); err == nil {
			for _, s := range list(v) {
				at := digStr(s, "renewal.due_at")
				if at == "" {
					at = digStr(s, "expires_at")
				}
				add("baremetal", digStr(s, "name"), digStr(s, "id"), at, map[string]any{"amount": dig(s, "renewal.amount"), "currency": dig(s, "renewal.currency")})
			}
		} else if forbidden(err) {
			skipped = append(skipped, "bare-metal renewals")
		}
	}
	sort.Slice(out, func(i, j int) bool { return fmt.Sprint(out[i]["date"]) < fmt.Sprint(out[j]["date"]) })
	return out, skipped
}

// serverPowerStates are the VPS servers' power states by service id, so a
// powered-off server that is still billed can be pointed out.
func serverPowerStates(ctx context.Context, e *engine.Engine) (map[string]string, []string) {
	states := map[string]string{}
	if e.CatalogTool("api_listServers") == nil {
		return states, nil
	}
	v, err := e.Invoke(ctx, "api_listServers", map[string]any{"limit": 100}, "")
	if err != nil {
		if forbidden(err) {
			return states, []string{"server power states"}
		}
		return states, nil
	}
	for _, s := range list(v) {
		states[digStr(s, "id")] = strings.ToLower(digStr(s, "instance_status"))
	}
	return states, nil
}

var stoppedStates = map[string]bool{"stopped": true, "off": true, "shutoff": true, "poweroff": true, "powered_off": true, "shutdown": true}

// savingsHints are concrete, checkable observations about where money goes.
func savingsHints(groups []any, power map[string]string) []string {
	var hints []string
	for _, g := range groups {
		gm := asMap(g)
		name := fmt.Sprint(gm["name"])
		id := digStr(gm, "service_id")
		hourly := num(dig(gm, "by_class.hourly"))
		deleted, _ := gm["is_deleted"].(bool)
		if deleted {
			continue
		}
		switch {
		case fmt.Sprint(gm["status"]) == "suspended" && hourly > 0:
			hints = append(hints, fmt.Sprintf("%s (service %s) is suspended but still billed by the hour (%s in this period): a suspended server keeps its resources until it is deleted.",
				name, id, toman(tomanOf(hourly))))
		case id != "" && stoppedStates[power[id]] && hourly > 0:
			hints = append(hints, fmt.Sprintf("%s (service %s) is powered off but still billed by the hour (%s in this period): a stopped server keeps its resources; if it is not needed, deleting it (after taking a backup) stops the charge.",
				name, id, toman(tomanOf(hourly))))
		}
		if traffic := num(dig(gm, "by_class.traffic")); traffic > 0 {
			hints = append(hints, fmt.Sprintf("%s paid %s for traffic overage (%v GB above its plan): a plan with more included traffic may cost less.",
				name, toman(tomanOf(traffic)), gm["traffic_gb"]))
		}
		if len(hints) >= 8 {
			break
		}
	}
	return hints
}

// ─── explain_charges ─────────────────────────────────────────────────────────

func explainCharges(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, billingUsageTool)
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "explain_charges",
		Title: "Explain the charges per service",
		Description: "Every charge of the period per service, in plain words: what each charge was (hourly usage, plan order or renewal, " +
			"minimum usage, IP change, traffic overage, ...), how it was worked out (hours, GB or times × unit price) and when. Optionally " +
			"one service (id or name) and a day-by-day total. Amounts in Toman. Read-only.",
		Schema: schema(map[string]any{
			"period":  periodProp,
			"from":    fromProp,
			"to":      toProp,
			"service": map[string]any{"type": "string", "description": "One service: its id, or (part of) its name."},
			"by_day":  map[string]any{"type": "boolean", "description": "Also the total of every day (Tehran dates)."},
		}),
		Class:   catalog.ClassRead,
		Product: catalog.LegacyKey,
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			p, err := resolvePeriod(args, time.Now())
			if err != nil {
				return engine.ErrorResult(err.Error())
			}
			extra := map[string]any{"group_by": "service"}
			service := str(args, "service")
			serviceID := ""
			if n, err := strconv.ParseInt(service, 10, 64); err == nil && n > 0 {
				serviceID = service
				extra["service_id"] = n
			}
			usage, err := e.Invoke(ctx, billingUsageTool, p.query(extra), "")
			if err != nil {
				return failed(e, "explain_charges", err)
			}
			u := asMap(dig(usage, "data"))
			groups := asList(u["groups"])
			if service != "" && serviceID == "" {
				groups = matchByName(groups, service)
				if len(groups) == 0 {
					return engine.TextResult("No service named like \"" + service + "\" was charged in this period. Call explain_charges without service to see every service.")
				}
			}

			const maxServices = 25
			services := []map[string]any{}
			othersTotal := 0.0
			for i, g := range groups {
				gm := asMap(g)
				if i >= maxServices {
					othersTotal += num(gm["total"])
					continue
				}
				services = append(services, explainGroup(gm))
			}
			out := map[string]any{
				"period":   p.describe(),
				"services": services,
				"totals": map[string]any{
					"net_toman":     tomanOf(dig(u, "totals.net")),
					"hourly_toman":  tomanOf(dig(u, "totals.by_class.hourly")),
					"one_off_toman": tomanOf(dig(u, "totals.by_class.one_off")),
					"traffic_toman": tomanOf(dig(u, "totals.by_class.traffic")),
					"credits_toman": tomanOf(dig(u, "totals.credits")),
				},
			}
			if othersTotal != 0 {
				out["other_services"] = map[string]any{"count": len(groups) - maxServices, "total_toman": tomanOf(othersTotal)}
			}
			if boolArg(args, "by_day", false) {
				day := p.query(map[string]any{"group_by": "day"})
				if serviceID != "" {
					day["service_id"] = extra["service_id"]
				}
				if v, err := e.Invoke(ctx, billingUsageTool, day, ""); err == nil {
					var days []map[string]any
					for _, d := range asList(dig(v, "data.groups")) {
						dm := asMap(d)
						days = append(days, compact(map[string]any{
							"date": dm["date"], "date_jalali": jalaliOfDate(fmt.Sprint(dm["date"])), "total_toman": tomanOf(dm["total"]),
							"traffic_toman": tomanOf(dig(dm, "by_class.traffic")), "one_off_toman": tomanOf(dig(dm, "by_class.one_off")),
						}))
					}
					out["by_day"] = days
				} else {
					out["by_day_error"] = err.Error()
				}
			}
			return engine.JSONResult(out, "Amounts are in Toman (rial ÷ 10). Hourly usage is billed for every hour a service exists, "+
				"powered on or off, until it is deleted. Explain each charge to the user in their language with its arithmetic.")
		},
	}
}

func explainGroup(gm map[string]any) map[string]any {
	var charges []map[string]any
	for _, c := range asList(gm["charges"]) {
		cm := asMap(c)
		charges = append(charges, compact(map[string]any{
			"what":             cm["label"],
			"type":             cm["charge_type"],
			"class":            cm["class"],
			"quantity":         cm["quantity"],
			"unit":             cm["unit"],
			"unit_price_toman": tomanFloat(cm["unit_cost"]),
			"total_toman":      tomanOf(cm["total"]),
			"from":             shortTime(cm["first_at"]),
			"to":               shortTime(cm["last_at"]),
			"explanation":      chargeExplanation(cm),
		}))
	}
	return compact(map[string]any{
		"name": gm["name"], "service_id": gm["service_id"], "resource_id": gm["resource_id"], "kind": gm["kind_label"],
		"status": gm["status"], "deleted": gm["is_deleted"], "plan": gm["plan_name"], "datacenter": gm["datacenter_name"],
		"total_toman": tomanOf(gm["total"]), "credits_toman": tomanOf(gm["credits"]), "charges": charges,
	})
}

// chargeExplanation is one charge in plain words with its arithmetic.
func chargeExplanation(c map[string]any) string {
	total := toman(tomanOf(c["total"]))
	unitPrice := tomanFloat(c["unit_cost"])
	q := c["quantity"]
	switch fmt.Sprint(c["class"]) {
	case "traffic":
		return fmt.Sprintf("%v GB of traffic above the plan's allowance × %s per GB = %s", q, tomanText(unitPrice), total)
	case "one_off":
		if n := num(q); n > 1 {
			return fmt.Sprintf("one-off charge, %v times × %s = %s", q, tomanText(unitPrice), total)
		}
		return "one-off charge of " + total
	}
	if num(c["total"]) < 0 {
		return "credit / reversal of " + toman(-tomanOf(c["total"]))
	}
	return fmt.Sprintf("%v hours × %s per hour = %s", q, tomanText(unitPrice), total)
}

func matchByName(groups []any, name string) []any {
	name = strings.ToLower(name)
	var out []any
	for _, g := range groups {
		if strings.Contains(strings.ToLower(fmt.Sprint(asMap(g)["name"])), name) {
			out = append(out, g)
		}
	}
	return out
}

// ─── explain_invoice ─────────────────────────────────────────────────────────

func explainInvoice(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, billingInvoiceTool)
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "explain_invoice",
		Title: "Explain an invoice line by line",
		Description: "One invoice with every line mapped to the service or resource it was for and what it was for (hourly usage, " +
			"renewal, IP change, traffic, ...), with quantity × unit price. invoice is its number (e.g. INV-18-3676-1790195404) or " +
			"\"latest\". Amounts in Toman. Read-only.",
		Schema: schema(map[string]any{
			"invoice": map[string]any{"type": "string", "pattern": "^([A-Za-z0-9-]{1,50})$", "description": "Invoice number, or latest."},
		}, "invoice"),
		Class:   catalog.ClassRead,
		Product: catalog.LegacyKey,
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			number := str(args, "invoice")
			if strings.EqualFold(number, "latest") {
				v, err := e.Invoke(ctx, "api_listInvoices", map[string]any{"limit": 1}, "")
				if err != nil {
					return failed(e, "explain_invoice", err)
				}
				l := list(v)
				if len(l) == 0 {
					return engine.TextResult("This account has no invoices yet.")
				}
				number = digStr(l[0], "number")
			}
			if number == "" {
				return engine.ErrorResult("invoice must be an invoice number (list them with call_api_read api_listInvoices) or latest.")
			}
			v, err := e.Invoke(ctx, billingInvoiceTool, map[string]any{"number": number}, "")
			if err != nil {
				return failed(e, "explain_invoice", err)
			}
			inv := asMap(dig(v, "data"))
			var groups []map[string]any
			for _, g := range asList(inv["groups"]) {
				gm := asMap(g)
				var lines []map[string]any
				for _, l := range asList(gm["lines"]) {
					lm := asMap(l)
					line := compact(map[string]any{
						"for": lm["name"], "service_id": lm["service_id"], "resource_id": lm["resource_id"], "deleted": lm["is_deleted"],
						"plan": lm["plan_name"], "datacenter": lm["datacenter_name"], "what": lm["charge_label"], "class": lm["class"],
						"quantity": lm["quantity"], "unit": lm["unit"], "unit_price_toman": tomanFloat(lm["unit_cost"]),
						"total_toman": tomanOf(lm["total"]), "from": shortTime(lm["first_at"]), "to": shortTime(lm["last_at"]),
					})
					line["explanation"] = fmt.Sprintf("%v %v × %s = %s", lm["quantity"], lm["unit"], tomanText(tomanFloat(lm["unit_cost"])), toman(tomanOf(lm["total"])))
					lines = append(lines, line)
				}
				groups = append(groups, map[string]any{"kind": gm["kind_label"], "total_toman": tomanOf(gm["total"]), "lines": lines})
			}
			out := map[string]any{
				"invoice":           inv["number"],
				"period":            dig(inv, "period.title"),
				"period_start":      shortTime(dig(inv, "period.start")),
				"period_end":        shortTime(dig(inv, "period.end")),
				"status":            inv["status"],
				"payment_status":    inv["payment_status"],
				"total_toman":       tomanOf(inv["total"]),
				"lines_total_toman": tomanOf(inv["lines_total"]),
				"lines_match_total": inv["matches_invoice_total"],
				"groups":            groups,
			}
			note := "Amounts are in Toman (rial ÷ 10). A usage invoice records charges already taken from the wallet hour by hour; " +
				"paying it at month end does not charge again."
			if m, ok := inv["matches_invoice_total"].(bool); ok && !m {
				note += " The lines do not add up to the invoice total: tell the user and suggest a support ticket."
			}
			return engine.JSONResult(out, note)
		},
	}
}

// ─── list_transactions ───────────────────────────────────────────────────────

func listTransactions(e *engine.Engine) *engine.Tool {
	scopes, ok := scopesOf(e, billingTransactionsTool)
	if !ok {
		return nil
	}
	return &engine.Tool{
		Name:  "list_transactions",
		Title: "Wallet transactions",
		Description: "The wallet's transactions in a period, newest first, each with what it was for (top-up through a gateway, " +
			"support credit, refund, month-end invoice payment, ...). type deposit or withdraw narrows it. Amounts in Toman. Read-only.",
		Schema: schema(map[string]any{
			"period": periodProp,
			"from":   fromProp,
			"to":     toProp,
			"type":   map[string]any{"type": "string", "enum": []string{"deposit", "withdraw"}},
			"page":   map[string]any{"type": "integer", "minimum": 1},
		}),
		Class:   catalog.ClassRead,
		Product: catalog.LegacyKey,
		Scopes:  scopes,
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			p, err := resolvePeriod(args, time.Now())
			if err != nil {
				return engine.ErrorResult(err.Error())
			}
			q := p.query(map[string]any{"per_page": 50})
			if t := str(args, "type"); t != "" {
				if t != "deposit" && t != "withdraw" {
					return engine.ErrorResult("type must be deposit or withdraw.")
				}
				q["type"] = t
			}
			if n, ok := intArg(args, "page"); ok && n > 0 {
				q["page"] = n
			}
			v, err := e.Invoke(ctx, billingTransactionsTool, q, "")
			if err != nil {
				return failed(e, "list_transactions", err)
			}
			data := asMap(dig(v, "data"))
			var items []map[string]any
			for _, t := range asList(data["items"]) {
				tm := asMap(t)
				amount := tomanOf(tm["amount"])
				if tm["mode"] == "withdraw" {
					amount = -abs64(amount)
				}
				at := fmt.Sprint(tm["created_at"])
				item := compact(map[string]any{
					"id": tm["id"], "date": shortTime(at), "type": tm["mode"], "amount_toman": amount, "for": tm["title"],
					"detail": tm["detail"], "reason": tm["reason"], "moves_money": tm["moves_money"],
					"invoice": tm["invoice_number"], "gateway": tm["gateway"],
				})
				if ts, err := time.Parse(time.RFC3339, at); err == nil {
					item["date_jalali"] = jalaliDate(ts)
				}
				if tm["currency"] != nil && tm["currency"] != "IRR" {
					item["currency"] = tm["currency"]
				}
				items = append(items, item)
			}
			out := map[string]any{"period": p.describe(), "transactions": items, "pagination": data["pagination"]}
			return engine.JSONResult(out, "Amounts are in Toman (rial ÷ 10); withdrawals are negative. moves_money false marks a "+
				"month-end invoice payment: it records usage already taken hour by hour, not a second charge (explain_invoice explains it). "+
				"Hourly usage itself is not a transaction: billing_summary and explain_charges show it.")
		},
	}
}

// ─── periods ─────────────────────────────────────────────────────────────────

type period struct {
	from, to time.Time
	label    string
}

func (p period) query(extra map[string]any) map[string]any {
	q := map[string]any{"from": p.from.Format(time.RFC3339), "to": p.to.Format(time.RFC3339)}
	for k, v := range extra {
		q[k] = v
	}
	return q
}

func (p period) describe() map[string]any {
	return map[string]any{
		"label": p.label, "from": p.from.In(Tehran).Format(time.RFC3339), "to": p.to.In(Tehran).Format(time.RFC3339),
		"jalali": jalaliDate(p.from) + " – " + jalaliDate(p.to), "timezone": "Asia/Tehran",
	}
}

// resolvePeriod reads period / from / to (Tehran calendar).
func resolvePeriod(args map[string]any, now time.Time) (period, error) {
	now = now.In(Tehran)
	day := func(t time.Time) time.Time { return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, Tehran) }
	var p period
	switch name := str(args, "period"); name {
	case "", "last_30_days":
		p = period{now.AddDate(0, 0, -30), now, "last 30 days"}
	case "today":
		p = period{day(now), now, "today"}
	case "yesterday":
		p = period{day(now).AddDate(0, 0, -1), day(now).Add(-time.Second), "yesterday"}
	case "last_7_days":
		p = period{now.AddDate(0, 0, -7), now, "last 7 days"}
	case "this_month":
		start, label := jalaliMonthStart(now, 0)
		p = period{start, now, label + " (this month so far)"}
	case "last_month":
		start, label := jalaliMonthStart(now, -1)
		end, _ := jalaliMonthStart(now, 0)
		p = period{start, end.Add(-time.Second), label}
	default:
		return period{}, fmt.Errorf("unknown period %q: use today, yesterday, last_7_days, last_30_days, this_month or last_month, or from/to", name)
	}
	if f := str(args, "from"); f != "" {
		t, err := parseBound(f, false)
		if err != nil {
			return period{}, err
		}
		p.from, p.label = t, "custom"
		if str(args, "to") == "" {
			p.to = now
		}
	}
	if s := str(args, "to"); s != "" {
		t, err := parseBound(s, true)
		if err != nil {
			return period{}, err
		}
		p.to, p.label = t, "custom"
	}
	if !p.from.Before(p.to) {
		return period{}, fmt.Errorf("from must be before to")
	}
	if p.to.Sub(p.from) > 366*24*time.Hour {
		return period{}, fmt.Errorf("the period may be at most 366 days")
	}
	return p, nil
}

func parseBound(s string, end bool) (time.Time, error) {
	if t, err := time.ParseInLocation("2006-01-02", s, Tehran); err == nil {
		if end {
			return t.Add(24*time.Hour - time.Second), nil
		}
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%q is not a date (YYYY-MM-DD, Gregorian) or an ISO 8601 time", s)
}

// ─── money and shape helpers ─────────────────────────────────────────────────

func num(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}

// tomanOf is a rial amount in whole Toman.
func tomanOf(v any) int64 { return int64(math.Round(num(v) / 10)) }

// tomanFloat is a rial unit price in Toman, to one decimal for small prices.
func tomanFloat(v any) float64 {
	t := num(v) / 10
	if math.Abs(t) >= 100 {
		return math.Round(t)
	}
	return math.Round(t*10) / 10
}

func tomanText(t float64) string {
	if t == math.Trunc(t) {
		return toman(int64(t))
	}
	return strconv.FormatFloat(t, 'f', 1, 64) + " Toman"
}

func abs64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func shortTime(v any) string {
	s, _ := v.(string)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(Tehran).Format("2006-01-02 15:04")
	}
	return s
}

func jalaliOfDate(s string) string {
	t, err := time.ParseInLocation("2006-01-02", s, Tehran)
	if err != nil {
		return ""
	}
	return jalaliDate(t)
}

func forbidden(err error) bool {
	st, _ := apiCode(err)
	return st == 401 || st == 403
}

// compact drops nil, empty and zero-amount fields so answers stay small.
func compact(m map[string]any) map[string]any {
	for k, v := range m {
		switch x := v.(type) {
		case nil:
			delete(m, k)
		case string:
			if x == "" {
				delete(m, k)
			}
		case int64:
			if x == 0 && strings.HasSuffix(k, "_toman") && k != "total_toman" {
				delete(m, k)
			}
		case bool:
			if !x && k == "deleted" {
				delete(m, k)
			}
		}
	}
	return m
}
