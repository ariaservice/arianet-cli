package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ariaservice/arianet-cli/internal/printer"
	"github.com/spf13/cobra"
)

// paas previews: preview environments (arianet-infra-tasks#5973). With
// previews on, every open pull/merge request to the branch an app deploys
// gets a temporary app of its own, <app>-pr-<n>, at the smallest size, built
// from the request's head on every commit and deleted when the request
// closes, when previews are turned off, or after expire_days without a
// commit. The API is /apps/{app}/previews.

// paasPreviewSettings is an app's previews settings.
type paasPreviewSettings struct {
	Enabled    bool  `json:"enabled"`
	ExpireDays int64 `json:"expire_days"`
}

// paasPreviewApp is a preview environment as the API lists it: an app with
// what makes it a preview.
type paasPreviewApp struct {
	paasApp
	Preview *struct {
		ParentID  int64   `json:"parent_id"`
		PR        int64   `json:"pr"`
		Branch    string  `json:"branch"`
		Commit    *string `json:"commit"`
		Title     *string `json:"title"`
		Author    *string `json:"author"`
		Commented bool    `json:"commented"`
		UpdatedAt string  `json:"updated_at"`
	} `json:"preview"`
}

func printPreviewSettings(app string, st paasPreviewSettings) {
	if !st.Enabled {
		printer.Info(fmt.Sprintf("Previews of %s are off: arianet paas previews enable --app %s", app, app))
		return
	}
	printer.Info(fmt.Sprintf("Previews of %s are on: each open pull/merge request gets %s-pr-<n>, deleted when it closes or after %d days without a commit.",
		app, app, st.ExpireDays))
}

func (s *paas) previewsCmd() *cobra.Command {
	list := func(cmd *cobra.Command, args []string) error {
		app, err := s.resolveApp(args)
		if err != nil {
			return err
		}
		cc, err := s.client()
		if err != nil {
			return nil
		}
		var raw json.RawMessage
		if err := cc.Get(appPath(app)+"/previews", nil, &raw); err != nil {
			return paasAPIError(err)
		}
		if jsonMode() {
			printRawJSON(raw)
			return nil
		}
		var answer struct {
			Data     []paasPreviewApp    `json:"data"`
			Settings paasPreviewSettings `json:"settings"`
		}
		if err := json.Unmarshal(raw, &answer); err != nil {
			return fmt.Errorf("unexpected answer: %w", err)
		}
		printPreviewSettings(app, answer.Settings)
		if len(answer.Data) == 0 {
			if answer.Settings.Enabled {
				printer.Info("No preview yet: one opens with the next pull/merge request to the deployed branch.")
			}
			return nil
		}
		rows := make([][]string, 0, len(answer.Data))
		for _, p := range answer.Data {
			pr, branch, commit, title, updated := "-", "-", "-", "-", "-"
			if v := p.Preview; v != nil {
				pr = "#" + strconv.FormatInt(v.PR, 10)
				branch = printer.CleanLine(v.Branch)
				if v.Commit != nil && *v.Commit != "" {
					commit = *v.Commit
					if len(commit) > 8 {
						commit = commit[:8]
					}
				}
				if v.Title != nil && *v.Title != "" {
					title = printer.CleanLine(*v.Title)
				}
				updated = v.UpdatedAt
			}
			rows = append(rows, []string{pr, p.Name, p.Status, branch, commit, title, p.URL, updated})
		}
		printer.New(cfg.Output).Table([]string{"PR", "App", "Status", "Branch", "Commit", "Title", "URL", "Updated"}, rows)
		return nil
	}

	put := func(app string, body map[string]any) error {
		cc, err := s.client()
		if err != nil {
			return nil
		}
		var a struct {
			Previews paasPreviewSettings `json:"previews"`
		}
		raw, err := paasSend(cc, "PUT", appPath(app)+"/previews", body, &a)
		if err != nil {
			return paasAPIError(err)
		}
		if jsonMode() {
			printRawJSON(raw)
			return nil
		}
		printPreviewSettings(app, a.Previews)
		return nil
	}

	cmd := &cobra.Command{
		Use: "previews [app]", Aliases: []string{"preview"},
		Short: "Preview environments: an app of its own for each open pull/merge request",
		Long: `With previews on, every open pull/merge request to the branch the app's services deploy gets a
temporary app of its own, <app>-pr-<n>, at https://<app>-pr-<n>.paas.arianet.app: the same services
at the smallest size (web scales to zero), no cron jobs, empty add-ons of its own and the app's
variables. It is built from the request's head on every commit and deleted when the request is
closed, when previews are turned off, or after --expire-days without a commit. A comment with its
URL goes on the request once it is live. Previews are billed like any app, each on its own line in
costs. Without a subcommand: the app's previews and its settings.`,
		Example: `  arianet paas previews --app shop
  arianet paas previews enable --app shop --expire-days 3
  arianet paas previews delete --app shop 12`,
		Args: cobra.MaximumNArgs(1),
		RunE: list,
	}

	listCmd := &cobra.Command{
		Use: "list [app]", Aliases: []string{"ls"}, Short: "The app's previews and its settings",
		Example: "  arianet paas previews list --app shop\n  arianet paas previews list shop -o json",
		Args:    cobra.MaximumNArgs(1), RunE: list,
	}

	var expireDays int64
	enable := &cobra.Command{
		Use: "enable [app]", Aliases: []string{"on"}, Short: "Turn previews on (or change --expire-days)",
		Example: "  arianet paas previews enable --app shop\n  arianet paas previews enable shop --expire-days 14",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			body := map[string]any{"enabled": true}
			if cmd.Flags().Changed("expire-days") {
				if expireDays < 1 || expireDays > 30 {
					return errors.New("--expire-days must be 1-30")
				}
				body["expire_days"] = expireDays
			}
			return put(app, body)
		},
	}
	enable.Flags().Int64Var(&expireDays, "expire-days", 7, "delete a preview after this many days without a commit (1-30)")

	var yesOff bool
	disable := &cobra.Command{
		Use: "disable [app]", Aliases: []string{"off"}, Short: "Turn previews off: the app's previews are deleted",
		Example: "  arianet paas previews disable --app shop\n  arianet paas previews disable shop --yes",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := s.resolveApp(args)
			if err != nil {
				return err
			}
			if !yesOff && !confirm(fmt.Sprintf("Turn previews of %s off? Every preview of it is deleted.", app)) {
				printer.Info("Cancelled.")
				return nil
			}
			return put(app, map[string]any{"enabled": false})
		},
	}
	disable.Flags().BoolVarP(&yesOff, "yes", "y", false, "skip the confirmation prompt")

	var yesDel bool
	del := &cobra.Command{
		Use: "delete [app] <pr>", Aliases: []string{"rm"}, Short: "Delete one preview now (the next commit to the request opens it again)",
		Example: "  arianet paas previews delete --app shop 12\n  arianet paas previews delete shop 12 --yes",
		Args:    cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			prArg := args[len(args)-1]
			app, err := s.resolveApp(args[:len(args)-1])
			if err != nil {
				return err
			}
			pr, err := strconv.ParseInt(strings.TrimPrefix(prArg, "#"), 10, 64)
			if err != nil || pr <= 0 {
				return fmt.Errorf("invalid pull/merge request number %q", prArg)
			}
			name := fmt.Sprintf("%s-pr-%d", app, pr)
			if !yesDel && !confirm(fmt.Sprintf("Delete preview %s?", name)) {
				printer.Info("Cancelled.")
				return nil
			}
			cc, err := s.client()
			if err != nil {
				return nil
			}
			if _, err := paasSend(cc, "DELETE", appPath(app)+"/previews/"+strconv.FormatInt(pr, 10), nil, nil); err != nil {
				return paasAPIError(err)
			}
			printer.Success(fmt.Sprintf("Preview %s is being deleted.", name))
			return nil
		},
	}
	del.Flags().BoolVarP(&yesDel, "yes", "y", false, "skip the confirmation prompt")

	cmd.AddCommand(listCmd, enable, disable, del)
	return cmd
}
