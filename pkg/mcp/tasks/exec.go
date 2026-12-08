package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ariaservice/arianet-cli/pkg/mcp/catalog"
	"github.com/ariaservice/arianet-cli/pkg/mcp/engine"
)

// Run Command (#1462): an AI assistant runs a shell command on the user's
// own server through the Arianet agent inside it (outbound connection, no
// SSH from Arianet). The exec API is reached through the gateway at
// /exec/v1 whether or not the catalog describes it yet.

// The token scopes of Run Command: ScopeExec runs commands, ScopeExecRead
// reads the agent's state and past results. No preset grants them.
const (
	ScopeExec     = "servers:exec"
	ScopeExecRead = "servers:exec:read"
)

// ExecScopes are the Run Command scopes, for a server that lists the scopes
// a connection can be granted.
var ExecScopes = []string{ScopeExec, ScopeExecRead}

const (
	// maxCommandBytes is the longest command the exec API takes.
	maxCommandBytes = 8 << 10
	// defaultCommandTimeout and maxCommandTimeout are in seconds.
	defaultCommandTimeout = 120
	maxCommandTimeout     = 900
	// commandWaitSeconds is how long the run call itself waits for the
	// result (the API's wait_seconds).
	commandWaitSeconds = 25
	// maxStreamShown bounds each of stdout and stderr in an answer.
	maxStreamShown = 16 << 10
)

// commandFollowWait bounds how long run_command keeps reading a command
// that is still running after the run call answered (tests shorten it).
var commandFollowWait = 30 * time.Second

// execProduct is the exec API: the catalog's entry when it has one, else
// the gateway's /exec/v1.
func execProduct(e *engine.Engine) catalog.Product {
	if p, ok := e.Product("exec"); ok {
		return p
	}
	return catalog.Product{Key: "exec", Title: "Run Command", Prefix: "/exec/v1", Scopes: ExecScopes}
}

// execCall calls the exec API and decodes its JSON answer. key is sent as
// Idempotency-Key ("" none). A refusal is an *engine.APIError.
func execCall(ctx context.Context, e *engine.Engine, method, p string, body any, key string) (any, error) {
	req := engine.Request{Method: method, Path: p, Agent: e.Options().Agent, Headers: map[string]string{}}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		req.Body = strings.NewReader(string(b))
		req.BodySize = int64(len(b))
		req.ContentType = "application/json"
	}
	if key != "" {
		req.Headers["Idempotency-Key"] = key
	}
	resp, err := e.Caller().Call(ctx, execProduct(e), "", req)
	if err != nil {
		return nil, err
	}
	v, _ := engine.DecodeJSON(resp.Body)
	return v, nil
}

var execServerProps = map[string]any{
	"server_id": map[string]any{"type": "integer", "minimum": 1, "description": "The server's id (cloud: cloud_listServers; vps: call_api_read api_listServers, or vps_listServers for a VPS in a region such as iran-1). Run Command is one central service: it takes no region, the id names the server."},
	"product":   map[string]any{"type": "string", "enum": []string{"cloud", "vps"}, "description": "cloud for a cloud server, vps for a VPS (an Iran-region VPS too)."},
}

// execTarget reads server_id and product.
func execTarget(args map[string]any) (sid, product string, res *engine.ToolResult) {
	sid, product = id(args, "server_id"), strings.ToLower(str(args, "product"))
	if sid == "" || (product != "cloud" && product != "vps") {
		return "", "", engine.ErrorResult("server_id (a positive number) and product (cloud or vps) are required.")
	}
	return sid, product, nil
}

func agentPath(product, sid string) string { return "/servers/" + product + "/" + sid + "/agent" }

// execGuide is how a model should use run_command.
const execGuide = "How to use it well: check the operating system first (cat /etc/os-release; uname -m) and use its package manager. " +
	"Prefer idempotent, non-interactive commands: DEBIAN_FRONTEND=noninteractive apt-get -y ..., dnf -y ..., systemctl --no-pager, " +
	"git --no-pager; never a command that waits for input (an editor, a pager, a password prompt, a confirmation without -y). " +
	"Run one logical step per call and read its result before the next. Never print secrets (private keys, passwords, tokens, .env " +
	"files): check that they exist instead of showing them. Commands run as root with /bin/sh -c."

// notEnabledText explains how the user turns Run Command on.
func notEnabledText(product, sid string) string {
	return "Run Command is not enabled on " + product + " server " + sid + ", so nothing was run. The user enables it in the Arianet panel (" +
		PanelURL + "): open the server, the «اجرای فرمان» (Run Command) card, enable it and run the one-line install command it shows " +
		"on the server as root. Then try again. Tell the user this in their language; do not try to install the agent yourself."
}

// offlineText says the agent is not connected.
func offlineText(product, sid string) string {
	return "The Arianet agent on " + product + " server " + sid + " is offline, so nothing was run: the server may be powered off, " +
		"rebooting or without network, or the agent service stopped. Ask the user to check that the server is running (in the panel, " +
		PanelURL + "); the agent reconnects by itself when the server is back."
}

// execFailed explains a failed exec call, with the Run Command refusals
// in plain words.
func execFailed(e *engine.Engine, tool, product, sid string, err error) *engine.ToolResult {
	switch _, code := apiCode(err); code {
	case "agent_not_enabled":
		return engine.ErrorResult(notEnabledText(product, sid))
	case "agent_offline":
		return engine.ErrorResult(offlineText(product, sid))
	}
	return failed(e, tool, err)
}

// ─── server_agent_status ─────────────────────────────────────────────────────

func serverAgentStatus(e *engine.Engine) *engine.Tool {
	props := map[string]any{
		"server_id":  execServerProps["server_id"],
		"product":    execServerProps["product"],
		"command_id": map[string]any{"type": "string", "pattern": "^cmd_[0-9A-Za-z]+$", "description": "Read the result of an earlier run_command instead (its command_id); server_id and product are then not needed."},
	}
	return &engine.Tool{
		Name:  "server_agent_status",
		Title: "Run Command agent status of a server",
		Description: "Whether Run Command is enabled on a server and its Arianet agent is online, with the server's OS, hostname and " +
			"agent version (check it before run_command). With command_id it reads the result of a command run_command left running.",
		Schema:  schema(props),
		Class:   catalog.ClassRead,
		Product: "exec",
		Scopes:  []string{ScopeExecRead, ScopeExec},
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			if cid := str(args, "command_id"); cid != "" {
				if !commandID.MatchString(cid) {
					return engine.ErrorResult("command_id must be the cmd_... id run_command answered.")
				}
				v, err := execCall(ctx, e, http.MethodGet, "/commands/"+cid, nil, "")
				if err != nil {
					return failed(e, "server_agent_status", err)
				}
				return commandResult(dig(v, "data"), v, "", "", "")
			}
			sid, product, bad := execTarget(args)
			if bad != nil {
				return bad
			}
			v, err := execCall(ctx, e, http.MethodGet, agentPath(product, sid), nil, "")
			if err != nil {
				if _, code := apiCode(err); code == "agent_not_enabled" {
					return engine.JSONResult(map[string]any{"server_id": sid, "product": product, "enabled": false, "online": false},
						notEnabledText(product, sid))
				}
				return failed(e, "server_agent_status", err)
			}
			st, _ := dig(v, "data").(map[string]any)
			if st == nil {
				st, _ = v.(map[string]any)
			}
			out := map[string]any{"server_id": sid, "product": product}
			for k, x := range st {
				out[k] = x
			}
			red, _ := engine.Redact(out)
			note := "Run Command is enabled and the agent is online: run_command can run commands on it."
			switch {
			case st["enabled"] == false:
				note = notEnabledText(product, sid)
			case st["online"] == false:
				note = offlineText(product, sid)
			}
			return engine.JSONResult(red, note)
		},
	}
}

var commandID = regexp.MustCompile(`^cmd_[0-9A-Za-z]+$`)

// ─── run_command ─────────────────────────────────────────────────────────────

func runCommand(e *engine.Engine) *engine.Tool {
	props := map[string]any{
		"server_id": execServerProps["server_id"],
		"product":   execServerProps["product"],
		"command": map[string]any{"type": "string", "minLength": 1, "maxLength": maxCommandBytes,
			"description": "The shell command, run as root with /bin/sh -c. Non-interactive; one logical step."},
		"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": maxCommandTimeout,
			"description": "Kill the command after this many seconds (default 120, at most 900)."},
		catalog.ArgConfirmToken: map[string]any{"type": "string", "description": "Only after the user approved this exact command: the confirm_token the first answer gave."},
		catalog.ArgApprovalID:   map[string]any{"type": "string", "description": "Only for a command that needed the user's approval in the Arianet panel, after they approved it: the approval_id the first answer gave."},
	}
	return &engine.Tool{
		Name:  "run_command",
		Title: "Run a command on a server",
		Description: "Run a shell command on the user's own Arianet server (cloud or VPS) through the Arianet agent inside it, and answer " +
			"its exit code, stdout and stderr. Run Command must be enabled on the server (server_agent_status tells). Every command is " +
			"shown to the user exactly, with the server, and runs only after their explicit yes; a dangerous command (deleting the " +
			"system, formatting or overwriting a disk, rebooting or shutting down, flushing the firewall, editing sshd_config, changing " +
			"passwords or users, piping a download into a shell) is approved by the user in the Arianet panel instead. Every command is " +
			"in the account's activity log. " + execGuide,
		Schema:      schema(props, "server_id", "product", "command"),
		Class:       catalog.ClassDestructive,
		Destructive: true,
		Product:     "exec",
		Scopes:      []string{ScopeExec},
		Run: func(ctx context.Context, args map[string]any) *engine.ToolResult {
			sid, product, bad := execTarget(args)
			if bad != nil {
				return bad
			}
			cmd, _ := args["command"].(string)
			if strings.TrimSpace(cmd) == "" {
				return engine.ErrorResult("command is required.")
			}
			if len(cmd) > maxCommandBytes {
				return engine.ErrorResult(fmt.Sprintf("command is %d bytes; at most %d. Split it into steps, or write a script to a file in smaller parts.", len(cmd), maxCommandBytes))
			}
			if !utf8.ValidString(cmd) {
				return engine.ErrorResult("command must be UTF-8 text.")
			}
			timeout := int64(defaultCommandTimeout)
			if _, given := args["timeout_seconds"]; given {
				n, ok := intArg(args, "timeout_seconds")
				if !ok || n < 1 || n > maxCommandTimeout {
					return engine.ErrorResult(fmt.Sprintf("timeout_seconds must be 1 to %d.", maxCommandTimeout))
				}
				timeout = n
			}

			// The agent's state first: nothing is asked of the user for a
			// server that cannot run it.
			host, osName := "", ""
			if v, err := execCall(ctx, e, http.MethodGet, agentPath(product, sid), nil, ""); err == nil {
				if v2 := dig(v, "data"); v2 != nil {
					v = v2
				}
				if dig(v, "enabled") == false {
					return engine.ErrorResult(notEnabledText(product, sid))
				}
				if dig(v, "online") == false {
					return engine.ErrorResult(offlineText(product, sid))
				}
				host, osName = digStr(v, "hostname"), digStr(v, "os")
			} else if _, code := apiCode(err); code == "agent_not_enabled" || code == "agent_offline" {
				return execFailed(e, "run_command", product, sid, err)
			}

			target := product + " server " + sid
			targetFa := "سرور " + sid
			if host != "" {
				target += " (" + host + ")"
				targetFa = "سرور «" + host + "» (شمارهٔ " + sid + ")"
			}
			if osName != "" {
				target += ", " + osName
			}
			c := engine.Confirmation{
				Tool:        "run_command",
				Class:       catalog.ClassDestructive,
				Destructive: true,
				Action: fmt.Sprintf("run_command: POST %s/exec/v1/servers/%s/%s/commands\nserver: %s\nruns as: root (/bin/sh -c), timeout %d s\ncommand:\n%s",
					e.Caller().BaseURL(), product, sid, target, timeout, engine.Indent(cmd, "  ")),
				Title:   "اجرای فرمان روی " + targetFa,
				Summary: "دستیار هوش مصنوعی می‌خواهد این فرمان را با دسترسی root روی " + targetFa + " اجرا کند:\n" + cmd,
				Tier:    e.TierOf("run_command"),
			}
			if reason := DangerousCommand(cmd); reason != "" {
				c.Note = "DANGEROUS COMMAND: it " + reason + ". It can make the server unreachable or lose data; approve it only if that is exactly what you want."
				c.Summary = "هشدار: این فرمان خطرناک است و ممکن است سرور را از دسترس خارج کند یا داده‌ها را پاک کند.\n" + c.Summary
				if e.Options().Panel != nil {
					c.Tier = engine.TierPanel
				}
			}
			ok, key, res := e.Approve(ctx, c, args)
			if !ok {
				return res
			}
			v, err := execCall(ctx, e, http.MethodPost, "/servers/"+product+"/"+sid+"/commands",
				map[string]any{"command": cmd, "timeout_seconds": timeout, "wait_seconds": min(commandWaitSeconds, timeout+5)}, key)
			if err != nil {
				return execFailed(e, "run_command", product, sid, err)
			}
			data, _ := dig(v, "data").(map[string]any)
			if data == nil {
				data, _ = v.(map[string]any)
			}
			if st := strings.ToLower(digStr(data, "status")); st == "agent_offline" {
				return engine.ErrorResult(offlineText(product, sid))
			}
			if cid := digStr(data, "id"); cid != "" && running(data) {
				data = followCommand(ctx, e, cid, data)
			}
			return commandResult(data, v, product, sid, target)
		},
	}
}

func running(d map[string]any) bool {
	st := strings.ToLower(digStr(d, "status"))
	return st == "queued" || st == "running"
}

// followCommand reads a running command until it ends (bounded).
func followCommand(ctx context.Context, e *engine.Engine, cid string, last map[string]any) map[string]any {
	ctx, cancel := context.WithTimeout(ctx, commandFollowWait)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return last
		case <-time.After(pollEvery):
		}
		v, err := execCall(ctx, e, http.MethodGet, "/commands/"+cid, nil, "")
		if err != nil {
			continue
		}
		d, _ := dig(v, "data").(map[string]any)
		if d == nil {
			d, _ = v.(map[string]any)
		}
		if d == nil {
			continue
		}
		last = d
		if !running(d) {
			return d
		}
	}
}

// commandResult shows a command's result: exit code, status and its
// output, secrets redacted and long output cut.
func commandResult(d any, whole any, product, sid, target string) *engine.ToolResult {
	m, _ := d.(map[string]any)
	if m == nil {
		m, _ = whole.(map[string]any)
	}
	if m == nil {
		return engine.ErrorResult("The exec API gave no readable answer.")
	}
	out := map[string]any{}
	for _, k := range []string{"id", "status", "exit_code", "started_at", "finished_at", "duration_ms"} {
		if x, ok := m[k]; ok && x != nil {
			key := k
			if k == "id" {
				key = "command_id"
			}
			out[key] = x
		}
	}
	if target != "" {
		out["server"] = target
	}
	truncated, _ := m["truncated"].(bool)
	redacted := false
	for _, k := range []string{"stdout", "stderr"} {
		s, _ := m[k].(string)
		s, r := RedactOutput(s)
		s, cut := capStream(s)
		out[k] = s
		redacted = redacted || r
		truncated = truncated || cut
	}
	out["truncated"] = truncated
	if redacted {
		out["redacted"] = true
	}
	st := strings.ToLower(digStr(m, "status"))
	var note string
	switch st {
	case "succeeded":
		note = "The command finished."
	case "failed":
		note = "The command failed (non-zero exit code): read stderr before trying anything else."
	case "timed_out":
		note = "The command was killed at its timeout. Run long jobs with a larger timeout_seconds (at most 900), or in the background (nohup ... > /var/log/job.log 2>&1 &) and check the log later."
	case "queued", "running":
		note = "Still running: read its result later with server_agent_status {command_id: " + digStr(m, "id") + "}. Do not run it again."
	case "agent_offline":
		note = offlineText(product, sid)
	}
	if truncated {
		note += " The output was cut; ask for less (e.g. | tail -n 100, | grep ...)."
	}
	if redacted {
		note += " Secrets in the output were redacted; never print them."
	}
	return engine.JSONResult(out, strings.TrimSpace(note))
}

// capStream keeps the end of a long output (where errors are).
func capStream(s string) (string, bool) {
	if len(s) <= maxStreamShown {
		return s, false
	}
	cut := s[len(s)-maxStreamShown:]
	for len(cut) > 0 && !utf8.RuneStart(cut[0]) {
		cut = cut[1:]
	}
	return fmt.Sprintf("[… first %d bytes cut]\n", len(s)-len(cut)) + cut, true
}

// ─── secrets in output ───────────────────────────────────────────────────────

var (
	privateKeyBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	// secretAssign is NAME=value or NAME: value (env files, configs,
	// YAML); the name is checked with engine.IsSecretKey.
	secretAssign = regexp.MustCompile(`(?m)\b([A-Za-z][A-Za-z0-9_.-]{1,63})(\s*[=:]\s*)("[^"\n]*"|'[^'\n]*'|[^\s"'#,;]+)`)
	bearer       = regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{16,}`)
)

// secretWord marks a variable name holding a secret beyond the field names
// engine.IsSecretKey knows (AWS_SECRET_ACCESS_KEY, STRIPE_API_KEY).
var secretWord = regexp.MustCompile(`(secret|password|passwd|private_key|access_key|api_key|apikey|auth_token)`)

func secretName(name string) bool {
	return engine.IsSecretKey(name) || (secretWord.MatchString(name) && !strings.HasPrefix(name, "public") && !strings.HasSuffix(name, "_file") && !strings.HasSuffix(name, "_path"))
}

// RedactOutput removes obvious secrets from a command's output the way
// engine.Redact does for answers: values of secret-named fields
// (PASSWORD=..., api_key: ...), passwords in connection URLs, private key
// blocks and bearer tokens. It reports whether it found any.
func RedactOutput(s string) (string, bool) {
	found := false
	if privateKeyBlock.MatchString(s) {
		s = privateKeyBlock.ReplaceAllString(s, "-----BEGIN PRIVATE KEY-----\n"+engine.Redacted+"\n-----END PRIVATE KEY-----")
		found = true
	}
	if r, ok := engine.RedactText(s); ok {
		s, found = r, true
	}
	s = secretAssign.ReplaceAllStringFunc(s, func(m string) string {
		p := secretAssign.FindStringSubmatch(m)
		name := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(p[1], "-", "_"), ".", "_"))
		if !secretName(name) || p[3] == engine.Redacted || strings.Trim(p[3], `"'`) == "" {
			return m
		}
		found = true
		return p[1] + p[2] + engine.Redacted
	})
	if bearer.MatchString(s) {
		s = bearer.ReplaceAllString(s, "${1}"+engine.Redacted)
		found = true
	}
	return s, found
}

// ─── dangerous commands ──────────────────────────────────────────────────────

var (
	// rmRoot is a target whose recursive removal wrecks the system.
	rmRoot = regexp.MustCompile(`^(/+\.?|/+\*|~/?\*?|\$HOME/?\*?|\$\{HOME\}/?\*?|/+(bin|boot|dev|etc|home|lib|lib32|lib64|opt|proc|root|run|sbin|srv|sys|usr|var)/*\*?)$`)
	// devWrite is a redirection onto a disk device.
	devWrite = regexp.MustCompile(`>\s*/dev/(sd|vd|xvd|hd|nvme|mmcblk|dm-|md|mapper/)`)
	// pipeToShell is a download run by a shell.
	pipeToShell = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(curl|wget|fetch)\b[^|;&\n]*\|\s*(sudo\s+(-\S+\s+)*)?(env\s+(\S+=\S*\s+)*)?(/\S*/)?(sh|bash|zsh|dash|ksh|ash|python[0-9.]*|perl|ruby|php)\b`),
		regexp.MustCompile(`(?i)\b(sh|bash|zsh|dash|ksh)\b[^;&\n]*(\$\(|<\(|` + "`" + `)\s*(curl|wget)\b`),
	}
	sshdConfig = regexp.MustCompile(`sshd_config`)
	// sshdWrite is a way of changing a file.
	sshdWrite = regexp.MustCompile(`(\bsed\b[^|;&\n]*\s-[a-zA-Z]*i|\bperl\b[^|;&\n]*\s-[a-zA-Z]*i|>|\btee\b|\b(cp|mv|rm|ln|truncate|install|chmod|chown|chattr|ed|ex|vi|vim|nvim|nano|emacs|pico|joe|augtool|dd|rsync|scp|curl|wget|patch|unlink|shred)\b)`)
	// wrappers run the command that follows them.
	wrappers = map[string]bool{"sudo": true, "doas": true, "env": true, "nohup": true, "time": true, "exec": true, "command": true, "builtin": true,
		"nice": true, "ionice": true, "timeout": true, "xargs": true, "sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "su": true,
		"setsid": true, "stdbuf": true, "chroot": true, "busybox": true, "watch": true, "then": true, "do": true, "else": true, "!": true}
	assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	// segmentSep splits a command line into simple commands.
	segmentSep = regexp.MustCompile("(\\|\\||&&|[;|&\\n(){}`]|\\$\\()")
)

// DangerousCommand says why a command is dangerous enough to be approved
// in the panel ("" when it is not): it removes the system, formats or
// overwrites a disk, powers the server off or reboots it, flushes or
// disables the firewall, edits sshd_config, changes passwords or users,
// or runs a download with a shell. It errs on the side of caution.
func DangerousCommand(cmd string) string {
	for _, re := range pipeToShell {
		if re.MatchString(cmd) {
			return "runs a downloaded script with a shell"
		}
	}
	if devWrite.MatchString(cmd) {
		return "writes onto a disk device"
	}
	if sshdConfig.MatchString(cmd) && sshdWrite.MatchString(cmd) {
		return "changes the SSH server's configuration (sshd_config), which can lock everyone out"
	}
	// Quotes do not hide a command: sh -c "reboot" is reboot.
	flat := strings.NewReplacer(`"`, " ", `'`, " ", `\`, " ").Replace(cmd)
	for _, seg := range segmentSep.Split(flat, -1) {
		if why := dangerousSimple(strings.Fields(seg)); why != "" {
			return why
		}
	}
	return ""
}

// dangerousSimple checks one simple command (its words).
func dangerousSimple(words []string) string {
	i := 0
	for i < len(words) {
		w := words[i]
		if wrappers[path.Base(w)] || assignment.MatchString(w) || strings.HasPrefix(w, "-") || isNumber(strings.TrimRight(w, "smhd")) || w == "root" {
			i++
			continue
		}
		break
	}
	if i >= len(words) {
		return ""
	}
	name, rest := path.Base(words[i]), words[i+1:]
	sub := ""
	for _, w := range rest {
		if !strings.HasPrefix(w, "-") {
			sub = w
			break
		}
	}
	switch {
	case name == "rm":
		recursive, noPreserve := false, false
		var targets []string
		for _, w := range rest {
			switch {
			case w == "--no-preserve-root":
				noPreserve = true
			case w == "--recursive":
				recursive = true
			case strings.HasPrefix(w, "--"):
			case strings.HasPrefix(w, "-"):
				if strings.ContainsAny(w, "rR") {
					recursive = true
				}
			default:
				targets = append(targets, w)
			}
		}
		if noPreserve {
			return "removes files with --no-preserve-root"
		}
		if recursive {
			for _, t := range targets {
				if rmRoot.MatchString(t) {
					return "recursively removes " + t
				}
			}
		}
	case strings.HasPrefix(name, "mkfs") || name == "mke2fs" || name == "mkswap" || name == "wipefs" || name == "fdisk" || name == "sfdisk" || name == "parted" || name == "sgdisk":
		return "formats or repartitions a disk (" + name + ")"
	case name == "dd":
		for _, w := range rest {
			if strings.HasPrefix(w, "of=/dev/") && w != "of=/dev/null" && w != "of=/dev/stdout" && w != "of=/dev/stderr" {
				return "writes onto a disk device with dd"
			}
		}
	case name == "shutdown" || name == "reboot" || name == "poweroff" || name == "halt" || name == "kexec":
		return "shuts the server down or reboots it (" + name + ")"
	case name == "init" || name == "telinit":
		if sub == "0" || sub == "6" {
			return "shuts the server down or reboots it (" + name + " " + sub + ")"
		}
	case name == "systemctl":
		switch sub {
		case "reboot", "poweroff", "halt", "kexec", "emergency", "rescue", "soft-reboot":
			return "shuts the server down or reboots it (systemctl " + sub + ")"
		case "stop", "disable", "mask", "kill":
			for _, w := range rest {
				switch strings.TrimSuffix(w, ".service") {
				case "ufw", "firewalld", "nftables", "iptables", "ip6tables", "netfilter-persistent", "ssh", "sshd", "networking", "NetworkManager", "systemd-networkd":
					return "stops the firewall, SSH or the network (systemctl " + sub + " " + w + ")"
				}
			}
		}
	case name == "service":
		if len(rest) >= 2 && (rest[1] == "stop") {
			switch rest[0] {
			case "ufw", "firewalld", "nftables", "iptables", "ssh", "sshd", "networking":
				return "stops the firewall, SSH or the network (service " + rest[0] + " stop)"
			}
		}
	case name == "iptables" || name == "ip6tables" || name == "iptables-legacy" || name == "iptables-nft" || name == "ip6tables-legacy" || name == "ip6tables-nft":
		for _, w := range rest {
			if w == "--flush" || w == "--delete-chain" || w == "--policy" || (strings.HasPrefix(w, "-") && !strings.HasPrefix(w, "--") && strings.ContainsAny(w, "FXP")) {
				return "flushes the firewall or changes its default policy (" + name + ")"
			}
		}
	case name == "nft":
		for _, w := range rest {
			if w == "flush" || w == "delete" || w == "destroy" {
				return "flushes or deletes firewall rules (nft " + w + ")"
			}
		}
	case name == "ufw":
		if sub == "disable" || sub == "reset" {
			return "disables or resets the firewall (ufw " + sub + ")"
		}
	case name == "firewall-cmd":
		for _, w := range rest {
			if w == "--panic-on" || strings.HasPrefix(w, "--set-default-zone=trusted") {
				return "changes the firewall wholesale (firewall-cmd " + w + ")"
			}
		}
	case name == "passwd" || name == "chpasswd" || name == "userdel" || name == "deluser":
		return "changes passwords or user accounts (" + name + ")"
	}
	return ""
}

func isNumber(s string) bool {
	if s == "" {
		return false
	}
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}
