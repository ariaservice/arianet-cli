package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

const (
	// maxListItems is how many items of a list an answer shows.
	maxListItems = 50
	// maxResultBytes bounds the text of one answer.
	maxResultBytes = 48 << 10
	redacted       = "[redacted]"
)

// secretKey matches the field names whose values are secrets. The anon and
// publishable keys of a BaaS project are public by design and stay visible.
var (
	secretKey = regexp.MustCompile(`(?i)^(password|passwd|pass|secret|token|access_token|refresh_token|id_token|api_key|apikey|private_key|privatekey|secret_key|secret_access_key|client_secret|service_key|service_role_key|service_role|jwt_secret|signing_key|webhook_secret|auth_value|root_password|db_password|database_password|connection_string|connection_uri|database_url|db_url|dsn|otp|totp_secret|recovery_codes|backup_codes|key_secret|plaintext|value_plain)$|(_password|_secret|_token|_private_key|_secret_key|_dsn)$`)
	publicKey = regexp.MustCompile(`(?i)^(anon_key|publishable_key|public_key|anon|publishable|token_type|token_id|token_name|token_prefix|secret_name|secret_id|secret_count|has_secret|has_password|password_set|secret_set|token_count|expires_at)$`)
	// connURL is a URL carrying a password (postgres://user:pass@host).
	connURL = regexp.MustCompile(`([a-z][a-z0-9+.-]*://[^:/@\s]+:)([^@\s]+)(@)`)
)

// isSecretKey reports whether a field of this name holds a secret.
func isSecretKey(k string) bool {
	return !publicKey.MatchString(k) && secretKey.MatchString(k)
}

// redact replaces secret values in v. It reports whether it found any.
// A "key"/"value" pair whose name is a secret kind (a revealed key) is
// redacted too.
func redact(v any) (any, bool) {
	switch t := v.(type) {
	case map[string]any:
		found := false
		out := make(map[string]any, len(t))
		for k, x := range t {
			if isSecretKey(k) {
				if s, ok := x.(string); ok && s != "" {
					out[k] = redacted
					found = true
					continue
				}
				if l, ok := x.([]any); ok && len(l) > 0 {
					out[k] = redacted
					found = true
					continue
				}
			}
			nx, f := redact(x)
			out[k] = nx
			found = found || f
		}
		// {"kind": "service", "key": "..."}: a revealed key's value.
		if kind, ok := t["kind"].(string); ok && (kind == "service" || kind == "secret" || kind == "database" || kind == "service_role") {
			for _, f := range []string{"key", "value"} {
				if s, ok := t[f].(string); ok && s != "" {
					out[f] = redacted
					found = true
				}
			}
		}
		return out, found
	case []any:
		found := false
		out := make([]any, len(t))
		for i, x := range t {
			nx, f := redact(x)
			out[i] = nx
			found = found || f
		}
		return out, found
	case string:
		if connURL.MatchString(t) {
			return connURL.ReplaceAllString(t, "${1}"+redacted+"${3}"), true
		}
	}
	return v, false
}

// decodeJSON parses an answer, keeping numbers as written.
func decodeJSON(b []byte) (any, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return v, true
}

// truncateList shortens the answer's list (the answer itself or its
// "data"/"items") to maxListItems and says how to get the rest.
func truncateList(v any, pageArgs []string) (any, string) {
	list, set := findList(v)
	if list == nil || len(list) <= maxListItems {
		return v, paginationHint(v, pageArgs)
	}
	note := fmt.Sprintf("showing the first %d of %d items", maxListItems, len(list))
	if len(pageArgs) > 0 {
		note += "; narrow the list or page with " + strings.Join(pageArgs, "/")
	}
	return set(list[:maxListItems]), note
}

func findList(v any) ([]any, func([]any) any) {
	switch t := v.(type) {
	case []any:
		return t, func(l []any) any { return l }
	case map[string]any:
		for _, k := range []string{"data", "items", "results", "rows"} {
			if l, ok := t[k].([]any); ok {
				return l, func(nl []any) any {
					out := make(map[string]any, len(t))
					for kk, vv := range t {
						out[kk] = vv
					}
					out[k] = nl
					return out
				}
			}
		}
	}
	return nil, nil
}

// paginationHint tells the model there is a next page.
func paginationHint(v any, pageArgs []string) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	var pg map[string]any
	if meta, ok := m["meta"].(map[string]any); ok {
		pg, _ = meta["pagination"].(map[string]any)
	}
	if pg == nil {
		pg, _ = m["pagination"].(map[string]any)
	}
	if pg != nil {
		if next, ok := pg["next_page"]; ok && next != nil {
			return fmt.Sprintf("more results: call again with page=%v", next)
		}
		cur, _ := asInt(pg["current_page"])
		last, _ := asInt(pg["last_page"])
		if cur > 0 && last > cur {
			return fmt.Sprintf("page %d of %d: call again with page=%d", cur, last, cur+1)
		}
	}
	for _, k := range []string{"next_cursor", "next", "cursor"} {
		if c, ok := m[k]; ok && c != nil && c != "" {
			return fmt.Sprintf("more results: call again with the cursor %v", c)
		}
	}
	if more, _ := m["has_more"].(bool); more {
		return "more results: " + strings.Join(pageArgs, "/")
	}
	return ""
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		return int(n), err == nil
	case float64:
		return int(t), true
	case int:
		return t, true
	}
	return 0, false
}

// render turns a value into the answer's text, bounded.
func render(v any) string {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return fmt.Sprint(v)
	}
	return capText(string(b))
}

func capText(s string) string {
	if len(s) <= maxResultBytes {
		return s
	}
	cut := s[:maxResultBytes]
	// Do not split a UTF-8 sequence.
	for len(cut) > 0 && cut[len(cut)-1]&0xC0 == 0x80 {
		cut = cut[:len(cut)-1]
	}
	if len(cut) > 0 && cut[len(cut)-1] >= 0xC0 {
		cut = cut[:len(cut)-1]
	}
	return cut + fmt.Sprintf("\n… [answer cut at %d KiB of %d KiB; ask for less, e.g. a filter or a smaller page]", maxResultBytes>>10, len(s)>>10)
}
