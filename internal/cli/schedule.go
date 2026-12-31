package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/scheduler"
)

var scheduleSubcommandShort = map[string]string{
	"list":       "List scheduled tasks",
	"show":       "Show details for a scheduled task",
	"deliveries": "List webhook delivery logs for a scheduled task",
	"create":     "Create a scheduled task",
	"edit":       "Update a scheduled task",
	"enable":     "Enable a scheduled task",
	"disable":    "Disable a scheduled task",
	"run":        "Run a scheduled task immediately",
	"delete":     "Delete a scheduled task",
}

func newScheduleCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{Use: "schedule", Short: "Manage scheduled tasks"}
	var flags workspaceFlags
	flags.bind(root)
	for _, name := range []string{"list", "show", "deliveries", "create", "edit", "enable", "disable", "run", "delete"} {
		var edit scheduler.Edit
		var when, at, zone, gateScript string
		var days []int
		var fresh, bind, enabled bool
		var limit int
		var webhookMethods []string
		var webhookSecret, webhookHMACHeader, webhookPromptTemplate string
		var webhookRateLimit, webhookRateWindow, webhookDedupeWindow int
		c := &cobra.Command{Use: name + " <id>", Short: scheduleSubcommandShort[name], Args: cobra.ExactArgs(1)}
		if name == "create" || name == "list" {
			c.Use, c.Args = name, cobra.NoArgs
		}
		if name == "show" {
			c.Aliases = []string{"inspect"}
		}
		if name == "run" {
			c.Aliases = []string{"run-now"}
		}
		f := c.Flags()
		if name == "deliveries" {
			f.IntVar(&limit, "limit", 20, "Maximum delivery records to return")
		}
		if name == "create" || name == "edit" {
			f.StringVar(&edit.Title, "title", "", "Display title")
			f.StringVar(&edit.Prompt, "prompt", "", "Message to send")
			f.StringVar(&gateScript, "gate-script", "", "Optional shell command that must exit 0 before dispatching")
			f.StringVar(&when, "schedule", "", "Duration, RFC3339 timestamp, webhook, or schedule JSON")
			f.StringVar(&at, "at", "", "Fixed time of day (HH:MM)")
			f.StringVar(&zone, "timezone", "", "Time zone for --at")
			f.IntSliceVar(&days, "weekdays", nil, "Days for --at (0 Sunday through 6 Saturday)")
			f.BoolVar(&fresh, "fresh-session", false, "Start with fresh provider context")
			f.BoolVar(&bind, "bind", false, "Bind to --thread, or detach with --bind=false")
			f.BoolVar(&enabled, "enabled", true, "Enable this schedule")
			f.StringSliceVar(&webhookMethods, "webhook-methods", nil, "Allowed HTTP methods for webhook schedules (GET, POST, PUT, PATCH)")
			f.StringVar(&webhookSecret, "webhook-secret", "", "Optional HMAC secret for webhook signature verification")
			f.StringVar(&webhookHMACHeader, "webhook-hmac-header", "", "HMAC signature header name (default X-Hub-Signature-256)")
			f.IntVar(&webhookRateLimit, "webhook-rate-limit", 0, "Maximum webhook requests per sliding window")
			f.IntVar(&webhookRateWindow, "webhook-rate-window", 0, "Sliding rate-limit window in seconds")
			f.IntVar(&webhookDedupeWindow, "webhook-dedupe-window", 0, "Deduplication window in seconds")
			f.StringVar(&webhookPromptTemplate, "webhook-prompt-template", "", "Prompt template rendered with webhook headers, query, and payload")
			c.MarkFlagsMutuallyExclusive("schedule", "at")
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				req := scheduler.Request{Action: name, Limit: limit, Edit: edit}
				if len(args) > 0 {
					req.ID = domain.ScheduledTaskID(args[0])
				}
				if len(args) == 0 || flags.project != "" || flags.thread != "" {
					target, err := flags.resolve(ctx, a)
					if err != nil {
						return err
					}
					req.Target = target
				}
				if when != "" {
					schedule, err := scheduler.ParseSchedule(when)
					if err != nil {
						return err
					}
					req.Schedule = &schedule
				}
				if at != "" {
					req.Schedule = &domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeFixedTime, TimeOfDay: at, TimeZone: zone, Weekdays: days}
				} else if zone != "" || len(days) > 0 {
					return fmt.Errorf("supply --at with --timezone or --weekdays")
				}
				hasWebhookFlags := f.Changed("webhook-methods") || f.Changed("webhook-secret") ||
					f.Changed("webhook-hmac-header") || f.Changed("webhook-rate-limit") ||
					f.Changed("webhook-rate-window") || f.Changed("webhook-dedupe-window") ||
					f.Changed("webhook-prompt-template")
				if hasWebhookFlags {
					if req.Schedule == nil {
						req.Schedule = &domain.ScheduledTaskSchedule{Type: domain.ScheduleTypeWebhook}
					}
					if req.Schedule.Type != domain.ScheduleTypeWebhook {
						return fmt.Errorf("webhook flags require --schedule webhook")
					}
					if req.Schedule.Webhook == nil {
						req.Schedule.Webhook = &domain.WebhookScheduleConfig{}
					}
					wh := req.Schedule.Webhook
					if f.Changed("webhook-methods") {
						wh.AllowedMethods = webhookMethods
					}
					if f.Changed("webhook-secret") || f.Changed("webhook-hmac-header") {
						if wh.HMAC == nil {
							wh.HMAC = &domain.WebhookHMACConfig{}
						}
						if f.Changed("webhook-secret") {
							wh.HMAC.Secret = webhookSecret
						}
						if f.Changed("webhook-hmac-header") {
							wh.HMAC.Header = webhookHMACHeader
						}
					}
					if f.Changed("webhook-rate-limit") || f.Changed("webhook-rate-window") {
						if wh.RateLimit == nil {
							wh.RateLimit = &domain.WebhookRateLimit{}
						}
						if f.Changed("webhook-rate-limit") {
							wh.RateLimit.MaxRequests = webhookRateLimit
						}
						if f.Changed("webhook-rate-window") {
							wh.RateLimit.WindowSec = webhookRateWindow
						}
					}
					if f.Changed("webhook-dedupe-window") {
						wh.DedupeWindowSec = webhookDedupeWindow
					}
					if f.Changed("webhook-prompt-template") {
						wh.PromptTemplate = webhookPromptTemplate
					}
				}
				if f.Changed("bind") {
					req.Bind = &bind
				} else if name == "edit" && flags.thread != "" {
					req.Bind = new(true)
				}
				if f.Changed("fresh-session") {
					req.FreshSession = &fresh
				}
				if f.Changed("enabled") {
					req.Enabled = &enabled
				}
				if f.Changed("gate-script") {
					req.GateScript = &gateScript
				}
				res, err := a.Schedule(ctx, req)
				if err != nil {
					return err
				}
				if name == "list" {
					return writeList(st, cmd, res.Tasks, "No schedules", "ID\tTITLE\tENABLED\tNEXT\tLAST RESULT", func(out io.Writer, task domain.ScheduledTask) {
						next := "-"
						if task.NextRunAt != nil {
							next = task.NextRunAt.Format(time.RFC3339)
						} else if task.Schedule.Type == domain.ScheduleTypeWebhook && task.Enabled {
							next = "webhook"
						}
						fmt.Fprintf(out, "%s\t%s\t%t\t%s\t%s\n", task.ID, task.Title, task.Enabled, next, task.LastRunStatus)
					})
				}
				if name == "deliveries" {
					return writeList(st, cmd, res.Deliveries, "No webhook deliveries", "ID\tTIME\tMETHOD\tSTATUS\tHTTP\tERROR", func(out io.Writer, d domain.WebhookDelivery) {
						errText := cmp.Or(strings.TrimSpace(d.Error), "-")
						fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%d\t%s\n", d.ID, d.ReceivedAt.Format(time.RFC3339), d.Method, d.Status, d.HTTPStatus, errText)
					})
				}
				if name == "delete" {
					return st.writeResult(cmd, res, "Deleted %s (%t)\n", req.ID, res.Deleted)
				}
				if st.asJSON {
					if res.Task != nil && (strings.TrimSpace(res.FallbackNotice) != "" || res.WebhookURL != "") {
						return st.writeJSON(cmd, struct {
							*domain.ScheduledTask
							FallbackNotice string `json:"fallbackNotice,omitempty"`
							WebhookURL     string `json:"webhookUrl,omitempty"`
						}{
							ScheduledTask:  res.Task,
							FallbackNotice: res.FallbackNotice,
							WebhookURL:     res.WebhookURL,
						})
					}
					return st.writeJSON(cmd, res.Task)
				}
				if strings.TrimSpace(res.FallbackNotice) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", res.FallbackNotice)
				}
				return writeScheduledTaskResult(cmd.OutOrStdout(), name, res.Task, res.WebhookURL)
			})
		}
		root.AddCommand(c)
	}
	return root
}

func writeScheduledTaskResult(out io.Writer, action string, task *domain.ScheduledTask, webhookURL string) error {
	if task == nil {
		fmt.Fprintln(out, "No scheduled task returned.")
		return nil
	}
	next := "-"
	if task.NextRunAt != nil {
		next = task.NextRunAt.Format(time.RFC3339)
	}
	if action != "show" {
		verb := map[string]string{
			"create":  "Created",
			"edit":    "Updated",
			"enable":  "Enabled",
			"disable": "Disabled",
			"run":     "Triggered",
		}[action]
		if verb == "" {
			verb = "Updated"
		}
		label := cmp.Or(strings.TrimSpace(task.Title), string(task.ID))
		if action == "run" {
			fmt.Fprintf(out, "%s schedule %s (%s, status=%s, next=%s)\n", verb, task.ID, label, cmp.Or(string(task.LastRunStatus), "idle"), next)
			return nil
		}
		state := "disabled"
		if task.Enabled {
			state = "enabled"
		}
		fmt.Fprintf(out, "%s schedule %s (%s, %s, next=%s)\n", verb, task.ID, label, state, next)
		if webhookURL != "" {
			fmt.Fprintf(out, "Webhook:   %s\n", webhookURL)
		}
		return nil
	}

	state := "disabled"
	if task.Enabled {
		state = "enabled"
	}
	fmt.Fprintf(out, "ID:        %s\n", task.ID)
	if strings.TrimSpace(task.Title) != "" {
		fmt.Fprintf(out, "Title:     %s\n", task.Title)
	}
	fmt.Fprintf(out, "Status:    %s (last result: %s, runs: %d)\n", state, cmp.Or(string(task.LastRunStatus), "idle"), task.RunCount)
	fmt.Fprintf(out, "Schedule:  %s\n", formatScheduledTaskSchedule(task.Schedule))
	fmt.Fprintf(out, "Next Run:  %s\n", next)
	if task.Schedule.Type == domain.ScheduleTypeWebhook && task.Schedule.Webhook != nil {
		wh := task.Schedule.Webhook
		if wh.HookID != "" {
			fmt.Fprintf(out, "Hook ID:   %s\n", wh.HookID)
		}
		if len(wh.AllowedMethods) > 0 {
			fmt.Fprintf(out, "Methods:   %s\n", strings.Join(wh.AllowedMethods, ", "))
		}
		if wh.HMAC != nil && wh.HMAC.SecretRef != "" {
			fmt.Fprintf(out, "HMAC:      %s (%s)\n", cmp.Or(wh.HMAC.Algorithm, "sha256"), cmp.Or(wh.HMAC.Header, scheduler.DefaultWebhookHMACHeader))
		}
		if wh.RateLimit != nil && wh.RateLimit.MaxRequests > 0 {
			fmt.Fprintf(out, "Rate:      %d req / %ds\n", wh.RateLimit.MaxRequests, wh.RateLimit.WindowSec)
		}
		if wh.DedupeWindowSec > 0 {
			fmt.Fprintf(out, "Dedupe:    %ds\n", wh.DedupeWindowSec)
		}
		if len(wh.Filters) > 0 {
			fmt.Fprintf(out, "Filters:   %d rule(s)\n", len(wh.Filters))
		}
		if strings.TrimSpace(wh.PromptTemplate) != "" {
			fmt.Fprintf(out, "Template:  %s\n", wh.PromptTemplate)
		}
	}
	if task.LastRunAt != nil {
		fmt.Fprintf(out, "Last Run:  %s\n", task.LastRunAt.Format(time.RFC3339))
	}
	if strings.TrimSpace(task.LastRunError) != "" {
		fmt.Fprintf(out, "Error:     %s\n", task.LastRunError)
	}
	if task.BoundThreadID != nil && *task.BoundThreadID != "" {
		fmt.Fprintf(out, "Thread:    %s\n", *task.BoundThreadID)
	} else if task.ProjectID != "" {
		fmt.Fprintf(out, "Project:   %s\n", task.ProjectID)
	}
	if task.FreshSession {
		fmt.Fprintln(out, "Session:   fresh")
	}
	if task.RuntimeMode != "" || task.InteractionMode != "" {
		fmt.Fprintf(out, "Modes:     runtime=%s, interaction=%s\n", cmp.Or(string(task.RuntimeMode), "-"), cmp.Or(string(task.InteractionMode), "-"))
	}
	if strings.TrimSpace(task.GateScript) != "" {
		fmt.Fprintf(out, "Gate:      %s\n", task.GateScript)
	}
	if strings.TrimSpace(task.Prompt) != "" {
		fmt.Fprintf(out, "Prompt:    %s\n", task.Prompt)
	}
	return nil
}

func formatScheduledTaskSchedule(s domain.ScheduledTaskSchedule) string {
	switch s.Type {
	case domain.ScheduleTypeInterval:
		return fmt.Sprintf("every %s", time.Duration(s.EveryMs)*time.Millisecond)
	case domain.ScheduleTypeFixedTime:
		parts := []string{"at " + cmp.Or(s.TimeOfDay, "-")}
		if s.TimeZone != "" {
			parts = append(parts, s.TimeZone)
		}
		if len(s.Weekdays) > 0 {
			days := make([]string, len(s.Weekdays))
			for i, d := range s.Weekdays {
				days[i] = strconv.Itoa(d)
			}
			parts = append(parts, "weekdays "+strings.Join(days, ","))
		}
		return strings.Join(parts, " ")
	case domain.ScheduleTypeOnce:
		if s.RunAt != nil {
			return "once at " + s.RunAt.Format(time.RFC3339)
		}
		return "once"
	case domain.ScheduleTypeWebhook:
		if s.Webhook != nil && len(s.Webhook.AllowedMethods) > 0 {
			return "webhook (" + strings.Join(s.Webhook.AllowedMethods, ", ") + ")"
		}
		return "webhook"
	default:
		return cmp.Or(string(s.Type), "-")
	}
}
