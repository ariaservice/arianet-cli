package catalog

import (
	"regexp"
	"strings"
)

// OpInfo is what classification looks at.
type OpInfo struct {
	Product     string
	Method      string // upper case
	Path        string
	OperationID string
	Summary     string
	Description string
	Tags        []string
	Permission  string   // x-permission / x-iam-action
	Codes       []string // x-codes
	Responses   []string // status codes the operation documents
	// Create is true when the gateway lists the path as an order path
	// (ServiceSpec.CreatePaths, limits.Create on a legacy route).
	Create bool
}

var (
	// quoteOp prices something without holding or buying it.
	quoteOp = regexp.MustCompile(`(?i)(^|[-_/])(quote|estimate|pricing|prices?)$`)
	// billableWord is any sign the call spends money.
	billableWord = regexp.MustCompile(`(?i)\b(orders?|ordering|renew|renewal|renews|top-?ups?|recharge|purchase|buy|checkout|pay|pays|payment|upgrade|downgrade|resize|change[_ -]?plan|subscribe|claim|billed|charged|charges?|debited|debit|paid plans?|add-on|overage|per message|per gb)\b`)
	// billablePerm is an IAM action that spends money.
	billablePerm = regexp.MustCompile(`(?i):(send|renew|order|lines:request|resize:manage)\b|:renew$`)
	// destructiveWord is any sign the call removes, replaces or cuts
	// something off.
	destructiveWord = regexp.MustCompile(`(?i)\b(delete|deletes|deleted|destroy|terminate|terminates|remove|removes|cancel|reinstall|rebuild|restore|restores|reset|resets|revoke|revokes|rotate|rotates|wipe|wiped|wipes|purge|drop|truncate|disable|disables|detach|power[-_ ]?off|shutdown|shut down|stop|rescue|rollback|roll back|overwrite|overwrites|replace|replaces|transfer|pitr|execute|password)\b`)
	destructivePerm = regexp.MustCompile(`(?i)(sql:execute|password|reinstall|:delete)`)
)

// Classify decides an operation's safety class. When unsure it errs toward
// the stricter class: a call that might cost money is billable, one that
// might remove something destructive, never the other way.
func Classify(op OpInfo) (class string, destructive bool, why string) {
	method := strings.ToUpper(op.Method)
	segs := literalSegments(op.Path)
	last := ""
	if len(segs) > 0 {
		last = segs[len(segs)-1]
	}
	if method == "GET" || method == "HEAD" || method == "OPTIONS" {
		return ClassRead, false, "GET reads"
	}

	// A path whose operation is a parameter (/actions/{op}) can be anything
	// the service offers, so it is treated as the worst of them.
	genericAction := strings.Contains(op.Path, "/actions/{") || strings.HasSuffix(op.Path, "/{op}")

	if method == "POST" && !genericAction && (quoteOp.MatchString(last) || quoteOp.MatchString(op.OperationID)) &&
		!has402(op) && !billablePerm.MatchString(op.Permission) {
		return ClassRead, false, "POST that prices without holding anything (" + last + ")"
	}

	destructive = method == "DELETE" || genericAction ||
		destructiveWord.MatchString(splitCamel(op.OperationID)+" "+strings.Join(segs, " ")+" "+op.Summary) ||
		destructivePerm.MatchString(op.Permission)

	switch {
	case op.Create:
		return ClassBillable, destructive, "the gateway lists it as an order path"
	// A DELETE stops what it removes from being charged: a 402 listed on it (often a shared
	// response template) does not make it a purchase. It is still destructive (#1468).
	case has402(op) && method != "DELETE":
		return ClassBillable, destructive, "answers 402 (insufficient balance)"
	case hasCode(op, "insufficient_balance") && method != "DELETE":
		return ClassBillable, destructive, "may answer insufficient_balance"
	case billablePerm.MatchString(op.Permission):
		return ClassBillable, destructive, "its permission " + op.Permission + " spends money"
	case billableWord.MatchString(splitCamel(op.OperationID) + " " + strings.Join(segs, " ")):
		return ClassBillable, destructive, "its name says it spends money"
	// A DELETE whose description says it stops being billed (deleteProject)
	// is not a purchase either: it stays destructive.
	case billableWord.MatchString(op.Summary+" "+op.Description) && method != "DELETE":
		return ClassBillable, destructive, "its description mentions a charge"
	case method != "DELETE" && last == "plan":
		return ClassBillable, destructive, "changes a plan"
	}
	if destructive {
		switch {
		case method == "DELETE":
			return ClassDestructive, true, "DELETE removes"
		case genericAction:
			return ClassDestructive, true, "a generic action endpoint (any operation)"
		default:
			return ClassDestructive, true, "its name or permission removes, replaces or resets"
		}
	}
	return ClassWrite, false, method + " changes state"
}

func has402(op OpInfo) bool {
	for _, r := range op.Responses {
		if r == "402" {
			return true
		}
	}
	return false
}

func hasCode(op OpInfo, code string) bool {
	for _, c := range op.Codes {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c)), code) {
			return true
		}
	}
	return false
}

// literalSegments are the path's segments that are not parameters.
func literalSegments(p string) []string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s == "" || strings.HasPrefix(s, "{") {
			continue
		}
		out = append(out, s)
	}
	return out
}

var camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// splitCamel turns renewServer into "renew Server" for word matching.
func splitCamel(s string) string {
	return camelBoundary.ReplaceAllString(s, "$1 $2")
}

var revealWord = regexp.MustCompile(`(?i)(^|[-_/ ])(reveal|secrets?|credentials?|password|connection[-_]?string|dsn)$`)

// IsReveal reports whether the operation exists to show a secret.
func IsReveal(method, path, operationID string) bool {
	segs := literalSegments(path)
	if len(segs) == 0 {
		return false
	}
	last := segs[len(segs)-1]
	return revealWord.MatchString(last) || strings.Contains(strings.ToLower(operationID), "reveal")
}
