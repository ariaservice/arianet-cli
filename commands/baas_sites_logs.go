package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// A site server's request records and console lines (arianet-infra-tasks
// #5796, baas-service docs/ssr.md "Request records and logs"): GET
// /sites/{site}/logs, newest first, kept 7 days. --follow reads again every
// few seconds and prints what is new, oldest first.

// siteLogPoll is the pause between reads with --follow; tests shorten it.
var siteLogPoll = 2 * time.Second

// siteLogMax is the API's largest page.
const siteLogMax = 500

// siteLog is one record: a request or a line.
type siteLog struct {
	ID         int64  `json:"id"`
	At         string `json:"at"`
	Kind       string `json:"kind"`
	Deployment *int64 `json:"deployment_id"`
	Level      string `json:"level"`
	Message    string `json:"message"`
	Code       string `json:"code"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	ColdStart  bool   `json:"cold_start"`
	RequestID  string `json:"request_id"`
}

// line is the record as one line of text, without control characters.
func (l siteLog) line() string {
	at := l.At
	if t, err := time.Parse(time.RFC3339Nano, l.At); err == nil {
		at = t.UTC().Format("2006-01-02 15:04:05")
	}
	dep := "-"
	if l.Deployment != nil {
		dep = "#" + strconv.FormatInt(*l.Deployment, 10)
	}
	var s string
	if l.Kind == "request" {
		s = fmt.Sprintf("%s %s %s %s %d %dms", at, dep, l.Method, l.Path, l.Status, l.DurationMS)
		if l.ColdStart {
			s += " cold-start"
		}
		if l.RequestID != "" {
			s += " id=" + l.RequestID
		}
	} else {
		level := strings.ToUpper(l.Level)
		if level == "" {
			level = "INFO"
		}
		s = fmt.Sprintf("%s %s %-5s %s", at, dep, level, l.Message)
		if l.Code != "" {
			s += " [" + l.Code + "]"
		}
	}
	return printer.CleanLine(s)
}

func (p *product) baasSiteLogsCmd() *cobra.Command {
	var site, kind, before string
	var limit int
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [project-id] [--site <name>] [--kind request|log] [--follow]",
		Short: "A site server's requests and console lines of the last 7 days (runtime node)",
		Long: `Print a site server's request records (method, path, status, duration, cold start) and the
lines it wrote (stdout as info, stderr as error, and the runtime's own start failures with their
code, e.g. bundle_mismatch, entry_missing, crash), oldest first. They are kept 7 days.
--kind keeps one of the two, --limit and --before page back in time, --follow keeps printing new
records until interrupted. Needs the baas:view scope.`,
		Example: `  arianet baas sites logs 12 --site web
  arianet baas sites logs --site web --kind log --limit 200
  arianet baas sites logs --site web --follow
  arianet baas sites logs --site web --before 2026-12-29T10:00:00Z -o json`,
		Args: projectArgsRange(0, 0),
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := withProject(args, 0, 0)
			if err != nil {
				return err
			}
			kind = strings.ToLower(strings.TrimSpace(kind))
			if kind != "" && kind != "request" && kind != "log" {
				return fmt.Errorf("--kind is request or log, not %q", kind)
			}
			if limit < 1 || limit > siteLogMax {
				return fmt.Errorf("--limit is 1 to %d", siteLogMax)
			}
			if before != "" {
				t, err := time.Parse(time.RFC3339, strings.TrimSpace(before))
				if err != nil {
					return fmt.Errorf("--before is an RFC 3339 time, e.g. 2026-12-29T10:00:00Z")
				}
				before = t.UTC().Format(time.RFC3339)
				if follow {
					return fmt.Errorf("--before and --follow cannot be combined")
				}
			}
			cc := p.client()
			if cc == nil {
				return nil
			}
			name, err := resolveSite(cc, args[0], site)
			if err != nil {
				return siteErr(err)
			}
			path := sitePath(args[0], name) + "/logs"
			read := func(n int) ([]siteLog, json.RawMessage, error) {
				q := url.Values{"limit": {strconv.Itoa(n)}}
				if kind != "" {
					q.Set("kind", kind)
				}
				if before != "" {
					q.Set("before", before)
				}
				var raw json.RawMessage
				if err := cc.Get(path, q, &raw); err != nil {
					return nil, nil, err
				}
				var out struct {
					Data []siteLog `json:"data"`
				}
				if err := json.Unmarshal(raw, &out); err != nil {
					return nil, nil, err
				}
				return out.Data, raw, nil
			}
			logs, raw, err := read(limit)
			if err != nil {
				handleAPIError(err)
				return nil
			}
			if jsonMode() && !follow {
				printRawJSON(raw)
				return nil
			}
			var last int64
			emit := func(w io.Writer, list []siteLog) {
				// Newest first from the API; printed oldest first.
				for i := len(list) - 1; i >= 0; i-- {
					l := list[i]
					if l.ID <= last {
						continue
					}
					last = l.ID
					if jsonMode() {
						b, _ := json.Marshal(l)
						fmt.Fprintln(w, string(b))
					} else {
						fmt.Fprintln(w, l.line())
					}
				}
			}
			if len(logs) == 0 && !follow {
				printer.Info(fmt.Sprintf("No %s of site %s in the last 7 days.", map[string]string{"": "requests or lines", "request": "requests", "log": "lines"}[kind], name))
				return nil
			}
			emit(os.Stdout, logs)
			if !follow {
				if len(logs) == limit {
					printer.Info(fmt.Sprintf("Older records: --before %s", logs[len(logs)-1].At))
				}
				return nil
			}
			for {
				time.Sleep(siteLogPoll)
				logs, _, err := read(siteLogMax)
				if err != nil {
					handleAPIError(err)
					return nil
				}
				emit(os.Stdout, logs)
				if siteLogFollowDone != nil && siteLogFollowDone() {
					return nil
				}
			}
		},
	}
	cmd.Flags().StringVar(&site, "site", "", "the site (default: the project's only site)")
	cmd.Flags().StringVar(&kind, "kind", "", "request (request records) or log (console lines); default both")
	cmd.Flags().IntVar(&limit, "limit", 100, "how many records (1-500), the newest")
	cmd.Flags().StringVar(&before, "before", "", "only records before this RFC 3339 time (page back)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new records until interrupted")
	return cmd
}

// siteLogFollowDone ends --follow in tests (nil: never).
var siteLogFollowDone func() bool
