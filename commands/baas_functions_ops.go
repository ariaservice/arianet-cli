package commands

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// Edge functions beyond deploy and secrets (arianet-infra-tasks#1373):
// settings, invoke, logs, stats, source, rollback and the project-wide
// functions config.

func (p *product) baasFunctionsExtraCmds() []*cobra.Command {
	var file string
	source := p.command(endpoint{use: "source <project-id> <name>", short: "List a version's text files, or print one with --file",
		example: "  arianet baas functions source 12 hello-world\n  arianet baas functions source 12 hello-world --version 3 --file index.ts", method: http.MethodGet, path: "/projects/{0}/functions/{1}/source", nargs: 2,
		query: []queryFlag{{"version", "version", "the version (default: the active one)"}},
		render: func(pr *printer.Printer, obj map[string]any) {
			data, _ := obj["data"].(map[string]any)
			files := itemsOf(data["files"])
			if file != "" {
				for _, f := range files {
					if str(f["path"]) == file {
						fmt.Print(str(f["content"]))
						return
					}
				}
				printer.Error(fmt.Sprintf("version %s has no text file %s", cell(data["version"]), file))
				os.Exit(1)
			}
			printFields(pr, data, cols("Version", "version", "Entrypoint", "entrypoint", "Binary files", "binary_files"))
			rows := make([][]string, 0, len(files))
			for _, f := range files {
				rows = append(rows, []string{str(f["path"]), strconv.Itoa(len(str(f["content"])))})
			}
			if len(rows) > 0 {
				pr.Table([]string{"File", "Bytes"}, rows)
			}
			printer.Info("Print one with --file <path>; download the whole bundle with arianet baas functions download.")
		}})
	source.Flags().StringVar(&file, "file", "", "print this file's text")

	return []*cobra.Command{
		p.command(endpoint{use: "update <project-id> <name>", short: "Change a function's settings (who may call it)", method: http.MethodPatch,
			path: "/projects/{0}/functions/{1}", nargs: 2, done: "Function {1} changed.",
			example: "  arianet baas functions update 12 stripe-webhook --verify-jwt=false",
			body:    []bodyFlag{{"verify-jwt", "verify_jwt", "bool", "a call needs a project JWT", true}}}),
		p.baasFunctionsInvokeCmd(),
		p.command(endpoint{use: "logs <project-id> <name>", short: "Show the function's invocations and console lines (7 days), newest first",
			example: "  arianet baas functions logs 12 hello-world --kind invocation --limit 50", method: http.MethodGet, path: "/projects/{0}/functions/{1}/logs", nargs: 2,
			query: []queryFlag{{"kind", "kind", "only log or invocation"}, {"limit", "limit", "at most this many"},
				{"before", "before", "the next page: entries before this ID"}},
			cols: cols("ID", "id", "Time", "at", "Kind", "kind", "Level", "level", "Status", "status", "ms", "duration_ms", "Method", "method",
				"Version", "version", "Message", "message")}),
		p.command(endpoint{use: "stats <project-id> <name>", short: "Show invocations, errors and the average duration (24h or 7d)",
			example: "  arianet baas functions stats 12 hello-world --range 7d", method: http.MethodGet, path: "/projects/{0}/functions/{1}/stats", nargs: 2,
			query: []queryFlag{{"range", "range", "24h (default) or 7d"}},
			render: func(pr *printer.Printer, obj map[string]any) {
				data, _ := obj["data"].(map[string]any)
				printFields(pr, data, cols("Range", "range", "Invocations", "invocations", "Errors", "errors", "Average ms", "avg_duration_ms"))
				printSubtable(pr, "Per period", data["points"], cols("From", "at", "Invocations", "invocations", "Errors", "errors", "Average ms", "avg_duration_ms"))
			}}),
		source,
		p.command(endpoint{use: "activate <project-id> <name> <version>", aliases: []string{"rollback"}, short: "Make an earlier version active again",
			example: "  arianet baas functions activate 12 hello-world 3 --yes", method: http.MethodPost, path: "/projects/{0}/functions/{1}/versions/{2}/activate", nargs: 3,
			confirm: "Make version {2} of function {1} the active one?", done: "Version {2} of function {1} is active."}),
		subgroup("config", "Settings of every function of the project", nil,
			p.command(endpoint{use: "get <project-id>", aliases: []string{"show"}, short: "Show the functions settings", example: "  arianet baas functions config get 12", method: http.MethodGet,
				path: "/projects/{0}/functions/config", nargs: 1, cols: cols("Service key in functions", "expose_service_key")}),
			p.command(endpoint{use: "set <project-id>", short: "Change the functions settings", method: http.MethodPut,
				path: "/projects/{0}/functions/config", nargs: 1, done: "Functions settings of project #{0} updated.",
				example: "  arianet baas functions config set 12 --expose-service-key=false",
				body:    []bodyFlag{{"expose-service-key", "expose_service_key", "bool", "functions get the service key as an environment variable", true}}}),
		),
	}
}

func (p *product) baasFunctionsInvokeCmd() *cobra.Command {
	var method, path, body, bodyFile, role string
	var headers []string
	cmd := &cobra.Command{
		Use:   "invoke [project-id] <name>",
		Short: "Call a deployed function as anon, service_role or nobody and print its answer",
		Example: `  arianet baas functions invoke 12 hello-world --body '{"name":"Ana"}'
  arianet baas functions invoke 12 report --method GET --path /daily --role service_role`,
		Args: projectArgsRange(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 1, 1)
			if err != nil {
				return err
			}
			if err := validateFunctionName(args[1]); err != nil {
				return err
			}
			req := map[string]any{}
			if method != "" {
				req["method"] = strings.ToUpper(method)
			}
			if path != "" {
				req["path"] = path
			}
			if role != "" {
				req["role"] = role
			}
			switch {
			case body != "" && bodyFile != "":
				return fmt.Errorf("give --body or --body-file, not both")
			case bodyFile != "":
				b, err := readFileOrStdin(bodyFile)
				if err != nil {
					return err
				}
				req["body"] = string(b)
			case body != "":
				req["body"] = body
			}
			if len(headers) > 0 {
				h := map[string]string{}
				for _, v := range headers {
					name, value, ok := strings.Cut(v, ":")
					if !ok {
						name, value, ok = strings.Cut(v, "=")
					}
					if !ok || strings.TrimSpace(name) == "" {
						return fmt.Errorf("--header %q is not Name: value", v)
					}
					h[strings.TrimSpace(name)] = strings.TrimSpace(value)
				}
				req["headers"] = h
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			var raw json.RawMessage
			if err := cc.Post(functionPath(args[0], args[1])+"/invoke", req, &raw); err != nil {
				handleAPIError(err)
				return nil
			}
			var out struct {
				Data struct {
					Status     int    `json:"status"`
					Body       string `json:"body"`
					Base64     bool   `json:"body_base64"`
					Truncated  bool   `json:"truncated"`
					DurationMS int64  `json:"duration_ms"`
				} `json:"data"`
			}
			if jsonMode() || json.Unmarshal(raw, &out) != nil {
				printRawJSON(raw)
				return nil
			}
			fmt.Fprintf(os.Stderr, "HTTP %d in %d ms\n", out.Data.Status, out.Data.DurationMS)
			if out.Data.Base64 {
				fmt.Fprintln(os.Stderr, "(binary body, base64)")
			}
			fmt.Println(out.Data.Body)
			if out.Data.Truncated {
				fmt.Fprintln(os.Stderr, "(the body was cut short)")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&method, "method", "", "HTTP method (default POST)")
	cmd.Flags().StringVar(&path, "path", "", "path after the function's URL, with a query if any")
	cmd.Flags().StringArrayVar(&headers, "header", nil, `a request header as "Name: value" (repeatable)`)
	cmd.Flags().StringVar(&body, "body", "", "the request body")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "read the request body from this file (- for standard input)")
	cmd.Flags().StringVar(&role, "role", "", "call as anon (default), service_role or none (no Authorization)")
	return cmd
}
