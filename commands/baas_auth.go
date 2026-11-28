package commands

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// The project's auth configuration: settings (URLs, sign-up, passwords,
// sessions, MFA, rate limits, SMTP, CAPTCHA), external providers, hooks,
// their secrets, email templates, a user's sessions and factors, and the
// audit and SMS logs (arianet-infra-tasks#1373). Settings changes need
// baas:projects:manage, a user's changes baas:auth-users:manage. A secret's
// value is never shown, except a hook secret generated with
// --generate-secret, once.

// renderEntries prints {"data": {"entries": [...], "total", "page"}}.
func renderEntries(columns []col, empty string) func(*printer.Printer, map[string]any) {
	return func(p *printer.Printer, obj map[string]any) {
		data, _ := obj["data"].(map[string]any)
		if data == nil {
			data = obj
		}
		items := itemsOf(data["entries"])
		if len(items) == 0 {
			printer.Info(empty)
			return
		}
		headers, rows := rowsOf(items, columns)
		p.Table(headers, rows)
		printPageFooter(map[string]any{"page": data["page"], "per_page": data["per_page"], "total": data["total"]})
	}
}

// authSettingsSections are the nested objects of the auth settings.
var authSettingsSections = []string{"sessions", "mfa", "rate_limits", "smtp", "captcha"}

func renderAuthSettings(section string) func(*printer.Printer, map[string]any) {
	return func(p *printer.Printer, obj map[string]any) {
		data, _ := obj["data"].(map[string]any)
		meta, _ := obj["meta"].(map[string]any)
		if data == nil {
			data = obj
		}
		show := func(name string) bool { return section == "" || section == name }
		if show("general") {
			scalars := map[string]any{}
			for k, v := range data {
				switch v.(type) {
				case map[string]any:
					continue
				}
				scalars[k] = v
			}
			printFields(p, scalars, nil)
		}
		for _, name := range authSettingsSections {
			if m, ok := data[name].(map[string]any); ok && show(name) {
				rows := [][]string{}
				keys := make([]string, 0, len(m))
				for k := range m {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					rows = append(rows, []string{strings.ReplaceAll(k, "_", " "), cell(m[k])})
				}
				p.TableAdvanced(strings.ReplaceAll(name, "_", " "), []string{"Field", "Value"}, rows)
			}
		}
		if show("providers") {
			renderAuthProviders(p, data, meta)
		}
		if show("hooks") {
			renderAuthHooks(p, data, meta)
		}
		if meta != nil && section == "" {
			printFields(p, meta, cols("Callback URL", "callback_url", "Secrets set", "secrets_set", "Plan has SMS", "plan_sms",
				"Template variables", "template_variables"))
		}
	}
}

// configured is the named objects of a settings map in name order, with
// the names the platform offers (known) listed too.
func configured(m map[string]any, known any) []string {
	seen := map[string]bool{}
	names := []string{}
	for _, k := range strings.Split(cell(known), ",") {
		if k != "-" && k != "" && !seen[k] {
			seen[k] = true
			names = append(names, k)
		}
	}
	rest := []string{}
	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(names, rest...)
}

func renderAuthProviders(p *printer.Printer, data, meta map[string]any) {
	m, _ := data["providers"].(map[string]any)
	rows := [][]string{}
	for _, name := range configured(m, meta["providers"]) {
		c, _ := m[name].(map[string]any)
		enabled := "no"
		if c != nil && c["enabled"] == true {
			enabled = "yes"
		}
		rows = append(rows, []string{name, enabled, cell(lookup(c, "client_id")), cell(lookup(c, "url")), cell(lookup(c, "scopes"))})
	}
	if len(rows) > 0 {
		p.TableAdvanced("Providers", []string{"Provider", "Enabled", "Client ID", "URL", "Scopes"}, rows)
	}
}

func renderAuthHooks(p *printer.Printer, data, meta map[string]any) {
	m, _ := data["hooks"].(map[string]any)
	rows := [][]string{}
	for _, kind := range configured(m, meta["hook_kinds"]) {
		c, _ := m[kind].(map[string]any)
		enabled := "no"
		if c != nil && c["enabled"] == true {
			enabled = "yes"
		}
		rows = append(rows, []string{kind, enabled, cell(lookup(c, "uri"))})
	}
	if len(rows) > 0 {
		p.TableAdvanced("Hooks", []string{"Hook", "Enabled", "URI"}, rows)
	}
}

var baasAuthSettingsFlags = []bodyFlag{
	{"site-url", "site_url", "string", "the app's URL (the default redirect after sign-in)", false},
	{"redirect-url", "redirect_allowlist", "strings", "the URLs a sign-in may redirect to (replaces the list)", false},
	{"email-enabled", "email_enabled", "bool", "sign-in with email", false},
	{"phone-enabled", "phone_enabled", "bool", "sign-in with a phone number", false},
	{"anonymous-enabled", "anonymous_enabled", "bool", "anonymous sign-ins", false},
	{"disable-signup", "disable_signup", "bool", "refuse new sign-ups", false},
	{"email-confirm-required", "email_confirm_required", "bool", "a new email must be confirmed before sign-in", false},
	{"phone-confirm-required", "phone_confirm_required", "bool", "a new phone must be confirmed before sign-in", false},
	{"password-min-length", "password_min_length", "int", "shortest password", false},
	{"password-required-characters", "password_required_characters", "string", `"", letters_digits, lower_upper_digits or lower_upper_digits_symbols`, false},
	{"leaked-password-protection", "leaked_password_protection", "bool", "refuse passwords known from leaks", false},
	{"otp-length", "otp_length", "int", "digits of a one-time code", false},
	{"otp-expiry", "otp_expiry_seconds", "int", "seconds a one-time code is valid", false},
	{"sms-enabled", "sms_enabled", "bool", "send SMS from the platform's line (within the plan)", false},
	{"app-name", "app_name", "string", "the app's name in messages", false},
	{"language", "language", "string", "language of the platform's messages: fa or en", false},
	{"jwt-expiry", "jwt_expiry_seconds", "int", "access token lifetime in seconds (300-604800)", false},
	{"secure-email-change", "secure_email_change", "bool", "an email change is confirmed at both addresses", false},
	{"secure-password-change", "secure_password_change", "bool", "a password change needs a recent sign-in", false},
	{"manual-linking", "manual_linking_enabled", "bool", "users may link identities themselves", false},
	{"session-timebox", "sessions.timebox_seconds", "int", "a session ends after this many seconds (0: never)", false},
	{"session-inactivity-timeout", "sessions.inactivity_timeout_seconds", "int", "a session ends after this many idle seconds (0: never)", false},
	{"single-session", "sessions.single_per_user", "bool", "one session per user (a new sign-in ends the others)", false},
	{"mfa-totp-enroll", "mfa.totp_enroll", "bool", "users may enroll authenticator apps", false},
	{"mfa-totp-verify", "mfa.totp_verify", "bool", "authenticator app codes are accepted", false},
	{"mfa-phone-enroll", "mfa.phone_enroll", "bool", "users may enroll phone factors", false},
	{"mfa-phone-verify", "mfa.phone_verify", "bool", "phone factor codes are accepted", false},
	{"mfa-max-factors", "mfa.max_enrolled_factors", "int", "most factors per user (1-20)", false},
	{"rate-emails-per-hour", "rate_limits.emails_per_hour", "int", "emails sent per hour (0: the plan's)", false},
	{"rate-sms-per-hour", "rate_limits.sms_per_hour", "int", "SMS sent per hour (0: the plan's)", false},
	{"rate-sign-in", "rate_limits.sign_in_per_5min", "int", "sign-ins per 5 minutes per address (0: the plan's)", false},
	{"rate-token-refresh", "rate_limits.token_refresh_per_5min", "int", "token refreshes per 5 minutes (0: the plan's)", false},
	{"rate-verify", "rate_limits.verify_per_5min", "int", "verifications per 5 minutes (0: the plan's)", false},
	{"rate-anonymous-per-hour", "rate_limits.anonymous_per_hour", "int", "anonymous sign-ins per hour (0: the plan's)", false},
	{"smtp-enabled", "smtp.enabled", "bool", "send email through your own SMTP server", false},
	{"smtp-host", "smtp.host", "string", "SMTP host", false},
	{"smtp-port", "smtp.port", "int", "SMTP port", false},
	{"smtp-user", "smtp.user", "string", "SMTP user (its password: auth secrets set smtp)", false},
	{"smtp-sender-email", "smtp.sender_email", "string", "sender address", false},
	{"smtp-sender-name", "smtp.sender_name", "string", "sender name", false},
	{"captcha-enabled", "captcha.enabled", "bool", "check a CAPTCHA on sign-up and sign-in", false},
	{"captcha-provider", "captcha.provider", "string", "hcaptcha or turnstile", false},
	{"captcha-site-key", "captcha.site_key", "string", "the CAPTCHA site key (its secret: auth secrets set captcha)", false},
}

// authSettings reads a project's auth settings and their meta.
func (p *product) authSettings(id string) (data, meta map[string]any, ok bool) {
	cc := p.client()
	if cc == nil {
		return nil, nil, false
	}
	var out struct {
		Data map[string]any `json:"data"`
		Meta map[string]any `json:"meta"`
	}
	if err := cc.Get("/projects/"+id+"/auth/settings", nil, &out); err != nil {
		handleAPIError(err)
		return nil, nil, false
	}
	return out.Data, out.Meta, true
}

// namedSetting is the prepare of providers set and hooks set: the current
// object of section.<name> with the flags given over it, sent alone.
func (p *product) namedSetting(section string) func([]string, map[string]any) (map[string]any, error) {
	return func(args []string, body map[string]any) (map[string]any, error) {
		data, _, ok := p.authSettings(args[0])
		if !ok {
			return nil, fmt.Errorf("could not read the auth settings")
		}
		all, _ := data[section].(map[string]any)
		cur, _ := all[args[1]].(map[string]any)
		if cur == nil {
			cur = map[string]any{}
		}
		return map[string]any{section: map[string]any{args[1]: mergeOver(cur, body)}}, nil
	}
}

// secretValue reads --value-file into body["value"].
func secretValue(valueFile *string) func([]string, map[string]any) (map[string]any, error) {
	return func(_ []string, body map[string]any) (map[string]any, error) {
		if *valueFile != "" {
			if body["value"] != nil {
				return nil, fmt.Errorf("give --value or --value-file, not both")
			}
			b, err := readFileOrStdin(*valueFile)
			if err != nil {
				return nil, err
			}
			body["value"] = strings.TrimRight(string(b), "\r\n")
		}
		if body["value"] == nil && body["generate"] != true {
			return nil, fmt.Errorf("give the value with --value-file (or --value), or --generate for a hook's signing secret")
		}
		return body, nil
	}
}

// templateBody reads --body-file into body["body"].
func templateBody(bodyFile *string) func([]string, map[string]any) (map[string]any, error) {
	return func(_ []string, body map[string]any) (map[string]any, error) {
		if *bodyFile != "" {
			b, err := readFileOrStdin(*bodyFile)
			if err != nil {
				return nil, err
			}
			body["body"] = string(b)
		}
		if body["subject"] == nil || body["body"] == nil {
			return nil, fmt.Errorf("--subject and --body-file (or --body) are required")
		}
		return body, nil
	}
}

func (p *product) baasAuthConfigCmds() []*cobra.Command {
	var section string
	get := p.command(endpoint{use: "get <project-id>", aliases: []string{"show"}, short: "Show the auth settings, providers and hooks",
		example: "  arianet baas auth settings get 12\n  arianet baas auth settings get 12 --section mfa -o json", method: http.MethodGet, path: "/projects/{0}/auth/settings", nargs: 1, render: func(pr *printer.Printer, obj map[string]any) {
			renderAuthSettings(section)(pr, obj)
		}})
	get.Flags().StringVar(&section, "section", "", "only general, sessions, mfa, rate_limits, smtp, captcha, providers or hooks")
	settings := subgroup("settings", "Show or change how the project's auth treats its users", []string{"config"},
		get,
		p.command(endpoint{use: "set <project-id>", short: "Change auth settings (only the flags given; --file for providers and hooks too)",
			method: http.MethodPut, path: "/projects/{0}/auth/settings", nargs: 1, rawBody: true, done: "Auth settings of project #{0} updated.",
			example: `  arianet baas auth settings set 12 --site-url https://shop.example.com --redirect-url https://shop.example.com/*
  arianet baas auth settings set 12 --disable-signup --mfa-totp-enroll --session-inactivity-timeout 86400
  arianet baas auth settings set 12 --rate-emails-per-hour 30 --password-min-length 10`,
			body: baasAuthSettingsFlags}),
	)

	var providerSecret string
	providerSet := p.command(endpoint{use: "set <project-id> <provider>", short: "Turn on or change an external sign-in provider (e.g. google, github, custom:<name>)",
		method: http.MethodPut, path: "/projects/{0}/auth/settings", nargs: 2, done: "Provider {1} of project #{0} updated.",
		example: `  arianet baas auth providers set 12 google --enabled --client-id 123.apps.example --secret-file ./google.secret
  arianet baas auth providers set 12 custom:corp --enabled --client-id cli --url https://id.example.com --scopes "openid email"`,
		body: []bodyFlag{
			{"enabled", "enabled", "bool", "sign-in with it is on", false},
			{"client-id", "client_id", "string", "the OAuth client ID", false},
			{"additional-client-id", "additional_client_ids", "strings", "more accepted client IDs (replaces the list)", false},
			{"url", "url", "string", "the issuer URL (custom providers; optional for gitlab and azure)", false},
			{"skip-nonce-check", "skip_nonce_check", "bool", "accept ID tokens without a nonce", false},
			{"name", "name", "string", "the name shown for a custom provider", false},
			{"scopes", "scopes", "string", "extra scopes, space separated", false},
		},
		prepare: func(args []string, body map[string]any) (map[string]any, error) {
			if providerSecret != "" {
				b, err := readFileOrStdin(providerSecret)
				if err != nil {
					return nil, err
				}
				if err := p.putAuthSecret(args[0], "provider:"+args[1], map[string]any{"value": strings.TrimRight(string(b), "\r\n")}); err != nil {
					return nil, err
				}
			}
			return p.namedSetting("providers")(args, body)
		}})
	providerSet.Flags().StringVar(&providerSecret, "secret-file", "", "read the client secret from this file (- for standard input); stored sealed")
	providers := subgroup("providers", "External sign-in providers (OAuth / OpenID Connect)", []string{"provider"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the providers and which are on", example: "  arianet baas auth providers list 12", method: http.MethodGet,
			path: "/projects/{0}/auth/settings", nargs: 1, render: renderAuthSettings("providers")}),
		providerSet,
		p.command(endpoint{use: "disable <project-id> <provider>", short: "Turn a provider off", example: "  arianet baas auth providers disable 12 custom:corp", method: http.MethodPut,
			path: "/projects/{0}/auth/settings", nargs: 2, fixed: map[string]any{"enabled": false}, done: "Provider {1} of project #{0} is off.",
			prepare: p.namedSetting("providers")}),
	)

	var generateHookSecret bool
	hookSet := p.command(endpoint{use: "set <project-id> <hook>", short: "Point an auth hook at a database function or an https URL",
		method: http.MethodPut, path: "/projects/{0}/auth/settings", nargs: 2, done: "Hook {1} of project #{0} updated.",
		example: `  arianet baas auth hooks set 12 custom_access_token --enabled --uri pg-functions://postgres/public/access_token_hook
  arianet baas auth hooks set 12 send_email --enabled --uri https://example.com/hooks/email --generate-secret`,
		body: []bodyFlag{
			{"enabled", "enabled", "bool", "the hook runs", false},
			{"uri", "uri", "string", "pg-functions://postgres/<schema>/<function> or an https:// URL", false},
		},
		prepare: func(args []string, body map[string]any) (map[string]any, error) {
			out, err := p.namedSetting("hooks")(args, body)
			if err != nil || !generateHookSecret {
				return out, err
			}
			return out, p.putAuthSecret(args[0], "hook:"+args[1], map[string]any{"generate": true})
		}})
	hookSet.Flags().BoolVar(&generateHookSecret, "generate-secret", false, "make a new signing secret for an https hook and show it once")
	hooks := subgroup("hooks", "Auth hooks: custom access token claims, send email or SMS yourself, verification attempts", []string{"hook"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the hooks and which are on", example: "  arianet baas auth hooks list 12", method: http.MethodGet,
			path: "/projects/{0}/auth/settings", nargs: 1, render: renderAuthSettings("hooks")}),
		hookSet,
		p.command(endpoint{use: "disable <project-id> <hook>", short: "Turn a hook off", example: "  arianet baas auth hooks disable 12 custom_access_token", method: http.MethodPut,
			path: "/projects/{0}/auth/settings", nargs: 2, fixed: map[string]any{"enabled": false}, done: "Hook {1} of project #{0} is off.",
			prepare: p.namedSetting("hooks")}),
	)

	var secretFile string
	secretSet := p.command(endpoint{use: "set <project-id> <name>", short: "Set a secret of the auth configuration (sealed; never shown again)",
		method: http.MethodPut, path: "/projects/{0}/auth/secrets/{1}", nargs: 2, done: "Secret {1} of project #{0} set.",
		example: `  arianet baas auth secrets set 12 smtp --value-file ./smtp.password
  arianet baas auth secrets set 12 hook:send_email --generate`,
		body: []bodyFlag{
			{"value", "value", "string", "the value (it stays in your shell history; prefer --value-file)", false},
			{"generate", "generate", "bool", "make a hook's signing secret and show it once", false},
		},
		prepare: secretValue(&secretFile)})
	secretSet.Flags().StringVar(&secretFile, "value-file", "", "read the value from this file (- for standard input)")
	secrets := subgroup("secrets", "Secrets of the auth configuration: provider:<name>, smtp, captcha, hook:<kind>", []string{"secret"},
		secretSet,
		p.command(endpoint{use: "unset <project-id> <name>", aliases: []string{"rm", "delete"}, short: "Remove a secret", example: "  arianet baas auth secrets unset 12 hook:send_email --yes", method: http.MethodDelete,
			path: "/projects/{0}/auth/secrets/{1}", nargs: 2, confirm: "Remove secret {1} of project #{0}?", done: "Secret {1} removed."}),
	)

	var smtpPasswordFile string
	smtpTest := p.command(endpoint{use: "test <project-id>", short: "Send a test message through the SMTP server (the flags given over the stored settings)",
		method: http.MethodPost, path: "/projects/{0}/auth/smtp/test", nargs: 1, done: "Test message handed to the SMTP server.",
		example: "  arianet baas auth smtp test 12 --to me@example.com",
		body: []bodyFlag{
			{"to", "to", "string", "the recipient", true},
			{"host", "host", "string", "SMTP host", false},
			{"port", "port", "int", "SMTP port", false},
			{"user", "user", "string", "SMTP user", false},
			{"sender-email", "sender_email", "string", "sender address", false},
			{"sender-name", "sender_name", "string", "sender name", false},
		},
		prepare: func(_ []string, body map[string]any) (map[string]any, error) {
			if smtpPasswordFile != "" {
				b, err := readFileOrStdin(smtpPasswordFile)
				if err != nil {
					return nil, err
				}
				body["password"] = strings.TrimRight(string(b), "\r\n")
			}
			return body, nil
		}})
	smtpTest.Flags().StringVar(&smtpPasswordFile, "password-file", "", "try this password instead of the stored one (read from the file, - for standard input)")
	smtp := subgroup("smtp", "Your own SMTP server (set it with auth settings set --smtp-*)", nil, smtpTest)

	var setBodyFile, previewBodyFile string
	tplBody := []bodyFlag{
		{"subject", "subject", "string", "the subject", false},
		{"body", "body", "string", "the HTML body (prefer --body-file)", false},
	}
	tplSet := p.command(endpoint{use: "set <project-id> <kind>", short: "Use your own template (signup, invite, magiclink, recovery, email_change, reauthentication)",
		method: http.MethodPut, path: "/projects/{0}/auth/templates/{1}", nargs: 2, done: "Template {1} of project #{0} saved.",
		example: `  arianet baas auth templates set 12 signup --subject "Confirm your account" --body-file signup.html`,
		body:    tplBody, prepare: templateBody(&setBodyFile)})
	tplSet.Flags().StringVar(&setBodyFile, "body-file", "", "read the HTML body from this file (- for standard input)")
	tplPreview := p.command(endpoint{use: "preview <project-id> <kind>", short: "Render a template with example data (nothing is stored or sent)",
		example: "  arianet baas auth templates preview 12 signup --subject 'Welcome to Shop' --body-file ./signup.html", method: http.MethodPost, path: "/projects/{0}/auth/templates/{1}/preview", nargs: 2, done: "Preview of {1}:",
		body: tplBody, prepare: templateBody(&previewBodyFile)})
	tplPreview.Flags().StringVar(&previewBodyFile, "body-file", "", "read the HTML body from this file (- for standard input)")
	templates := subgroup("templates", "The emails auth sends: confirm sign-up, invite, magic link, recovery, email change", []string{"template", "emails"},
		p.command(endpoint{use: "list <project-id>", aliases: []string{"ls"}, short: "List the templates and which are your own", example: "  arianet baas auth templates list 12", method: http.MethodGet,
			path: "/projects/{0}/auth/templates", nargs: 1, cols: cols("Kind", "kind", "Yours", "custom", "Subject", "subject", "Updated", "updated_at")}),
		p.baasTemplateGetCmd(),
		tplSet, tplPreview,
		p.command(endpoint{use: "reset <project-id> <kind>", short: "Go back to the platform's message", example: "  arianet baas auth templates reset 12 recovery --yes", method: http.MethodDelete,
			path: "/projects/{0}/auth/templates/{1}", nargs: 2, confirm: "Drop your template {1} of project #{0}?", done: "Template {1} reset."}),
	)

	audit := p.command(endpoint{use: "audit <project-id>", short: "Show the auth events (sign-ins, sign-ups, token refreshes...), newest first",
		example: "  arianet baas auth audit 12 --action login --from 2026-11-01T00:00:00Z\n  arianet baas auth audit 12 --search ana@example.com", method: http.MethodGet, path: "/projects/{0}/auth/audit", nargs: 1,
		query: []queryFlag{{"page", "page", "page number"}, {"per-page", "per_page", "entries per page"}, {"action", "action", "only this action, e.g. login"},
			{"actor", "actor_id", "only this user's"}, {"search", "q", "search the entries"}, {"ip", "ip", "only from this address"},
			{"from", "from", "only after this time (RFC 3339)"}, {"to", "to", "only before this time (RFC 3339)"}},
		render: renderEntries(cols("Time", "created_at", "Action", "payload.action", "Actor", "payload.actor_username", "Actor ID", "payload.actor_id",
			"IP", "ip_address"), "No auth events.")})
	sms := p.command(endpoint{use: "sms <project-id>", short: "Show the SMS log: each code sent, its delivery state, line and operator",
		example: "  arianet baas auth sms 12 --phone 09121234567", method: http.MethodGet, path: "/projects/{0}/auth/sms", nargs: 1,
		query: []queryFlag{{"page", "page", "page number"}, {"per-page", "per_page", "entries per page"}, {"phone", "phone", "only this phone number"}},
		render: renderEntries(cols("Time", "created_at", "Phone", "phone", "Kind", "kind", "Code", "code_hint", "Status", "status",
			"Line", "sender", "Operator", "provider", "Delivered", "delivered_at", "Error", "error"), "No SMS sent.")})

	return []*cobra.Command{settings, providers, hooks, secrets, smtp, templates, audit, sms}
}

// putAuthSecret sets one auth secret, printing a value the service shows
// once (a generated hook secret).
func (p *product) putAuthSecret(id, name string, body map[string]any) error {
	cc := p.client()
	if cc == nil {
		return fmt.Errorf("no client")
	}
	var out struct {
		Data struct {
			Value string `json:"value"`
		} `json:"data"`
	}
	if err := cc.Put("/projects/"+id+"/auth/secrets/"+url.PathEscape(name), body, &out); err != nil {
		handleAPIError(err)
		return err
	}
	if out.Data.Value != "" {
		fmt.Printf("  Secret %s: %s\n", name, printer.CleanLine(out.Data.Value))
		fmt.Println("  It is shown only this once - save it now.")
	} else {
		printer.Success(fmt.Sprintf("Secret %s set.", name))
	}
	return nil
}

func (p *product) baasTemplateGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "get [project-id] <kind>",
		Short:   "Print a template's subject and body",
		Example: "  arianet baas auth templates get 12 signup",
		Args:    projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			data, ok := p.fetchData("/projects/"+args[0]+"/auth/templates", nil)
			if !ok {
				return nil
			}
			for _, t := range itemsOf(data) {
				if str(t["kind"]) != args[1] {
					continue
				}
				if jsonMode() {
					printer.New(cfg.Output).PrintJSON(t)
					return nil
				}
				fmt.Printf("Subject: %s\n\n%s\n", str(t["subject"]), str(t["body"]))
				return nil
			}
			return fmt.Errorf("no template %q (arianet baas auth templates list)", args[1])
		},
	}
}

// baasAuthUserCmds are a user's changes, sessions and factors.
func (p *product) baasAuthUserCmds() []*cobra.Command {
	sessions := subgroup("sessions", "A user's sessions", []string{"session"},
		p.command(endpoint{use: "list <project-id> <user-id>", aliases: []string{"ls"}, short: "List a user's sessions", example: "  arianet baas auth users sessions list 12 6f1c2a9e-4b7d-4e1a-9c3f-2d8b5a7e1f40", method: http.MethodGet,
			path: "/projects/{0}/auth/users/{1}/sessions", nargs: 2,
			cols: cols("ID", "id", "Created", "created_at", "Refreshed", "refreshed_at", "Ends", "not_after", "AAL", "aal", "IP", "ip", "User agent", "user_agent")}),
		p.command(endpoint{use: "revoke <project-id> <user-id> <session-id>", short: "End one session", example: "  arianet baas auth users sessions revoke 12 6f1c2a9e-4b7d-4e1a-9c3f-2d8b5a7e1f40 0d9e8f7a-6b5c-4d3e-2f1a-0b9c8d7e6f5a --yes", method: http.MethodDelete,
			path: "/projects/{0}/auth/users/{1}/sessions/{2}", nargs: 3, confirm: "End session {2} of user {1}?", done: "Session {2} ended."}),
		p.command(endpoint{use: "revoke-all <project-id> <user-id>", short: "End every session of a user (signs them out everywhere)", example: "  arianet baas auth users sessions revoke-all 12 6f1c2a9e-4b7d-4e1a-9c3f-2d8b5a7e1f40 --yes", method: http.MethodDelete,
			path: "/projects/{0}/auth/users/{1}/sessions", nargs: 2, confirm: "Sign user {1} out everywhere?", done: "Every session of user {1} ended."}),
	)
	factors := subgroup("factors", "A user's MFA factors", []string{"factor", "mfa"},
		p.command(endpoint{use: "list <project-id> <user-id>", aliases: []string{"ls"}, short: "List a user's MFA factors", example: "  arianet baas auth users factors list 12 6f1c2a9e-4b7d-4e1a-9c3f-2d8b5a7e1f40", method: http.MethodGet,
			path: "/projects/{0}/auth/users/{1}/factors", nargs: 2,
			cols: cols("ID", "id", "Name", "friendly_name", "Type", "factor_type", "Status", "status", "Phone", "phone", "Created", "created_at")}),
		p.command(endpoint{use: "delete <project-id> <user-id> <factor-id>", aliases: []string{"rm"}, short: "Remove an MFA factor (its sessions go back to aal1)",
			example: "  arianet baas auth users factors delete 12 6f1c2a9e-4b7d-4e1a-9c3f-2d8b5a7e1f40 b2e4c6d8-1a3f-4c5e-8d7b-9f0a1b2c3d4e --yes", method: http.MethodDelete, path: "/projects/{0}/auth/users/{1}/factors/{2}", nargs: 3,
			confirm: "Remove factor {2} of user {1}?", done: "Factor {2} removed."}),
	)
	return []*cobra.Command{
		p.command(endpoint{use: "update <project-id> <user-id>", short: "Change a user: email, phone, password, confirmation, metadata, ban",
			method: http.MethodPut, path: "/projects/{0}/auth/users/{1}", nargs: 2, done: "User {1} changed.",
			example: `  arianet baas auth users update 12 6f1c... --email-confirm
  arianet baas auth users update 12 6f1c... --ban 24h
  arianet baas auth users update 12 6f1c... --ban none --app-metadata '{"role":"editor"}'`,
			body: []bodyFlag{
				{"email", "email", "string", "new email address", false},
				{"phone", "phone", "string", "new phone number", false},
				{"password", "password", "string", "new password", false},
				{"email-confirm", "email_confirm", "bool", "mark the email as confirmed", false},
				{"phone-confirm", "phone_confirm", "bool", "mark the phone as confirmed", false},
				{"ban", "ban_duration", "string", `ban for this long (e.g. 24h, 876000h), or "none" to lift a ban`, false},
				{"user-metadata", "user_metadata", "json", "user metadata as a JSON object", false},
				{"app-metadata", "app_metadata", "json", "app metadata as a JSON object", false},
			}}),
		p.command(endpoint{use: "send <project-id> <user-id>", short: "Send the user a magic link (or code) or a password recovery message",
			method: http.MethodPost, path: "/projects/{0}/auth/users/{1}/send", nargs: 2, done: "Message sent to user {1}.",
			example: "  arianet baas auth users send 12 6f1c... --type recovery",
			body:    []bodyFlag{{"type", "type", "string", "magiclink or recovery", true}}}),
		sessions, factors,
	}
}
