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
	"list":    "List scheduled tasks",
	"show":    "Show details for a scheduled task",
	"create":  "Create a scheduled task",
	"edit":    "Update a scheduled task",
	"enable":  "Enable a scheduled task",
	"disable": "Disable a scheduled task",
	"run":     "Run a scheduled task immediately",
	"delete":  "Delete a scheduled task",
}

func newScheduleCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{Use: "schedule", Short: "Manage scheduled tasks"}
	var flags workspaceFlags
	flags.bind(root)
	for _, name := range []string{"list", "show", "create", "edit", "enable", "disable", "run", "delete"} {
		var edit scheduler.Edit
		var when, at, zone, gateScript string
		var days []int
		var fresh, bind, enabled bool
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
		if name == "create" || name == "edit" {
			f.StringVar(&edit.Title, "title", "", "Display title")
			f.StringVar(&edit.Prompt, "prompt", "", "Message to send")
			f.StringVar(&gateScript, "gate-script", "", "Optional shell command that must exit 0 before dispatching")
			f.StringVar(&when, "schedule", "", "Duration, RFC3339 timestamp or schedule JSON")
			f.StringVar(&at, "at", "", "Fixed time of day (HH:MM)")
			f.StringVar(&zone, "timezone", "", "Time zone for --at")
			f.IntSliceVar(&days, "weekdays", nil, "Days for --at (0 Sunday through 6 Saturday)")
			f.BoolVar(&fresh, "fresh-session", false, "Start with fresh provider context")
			f.BoolVar(&bind, "bind", false, "Bind to --thread, or detach with --bind=false")
			f.BoolVar(&enabled, "enabled", true, "Enable this schedule")
			c.MarkFlagsMutuallyExclusive("schedule", "at")
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				req := scheduler.Request{Action: name, Edit: edit}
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
						}
						fmt.Fprintf(out, "%s\t%s\t%t\t%s\t%s\n", task.ID, task.Title, task.Enabled, next, task.LastRunStatus)
					})
				}
				if name == "delete" {
					return st.writeResult(cmd, res, "Deleted %s (%t)\n", req.ID, res.Deleted)
				}
				if st.asJSON {
					if res.Task != nil && strings.TrimSpace(res.FallbackNotice) != "" {
						return st.writeJSON(cmd, struct {
							*domain.ScheduledTask
							FallbackNotice string `json:"fallbackNotice,omitempty"`
						}{
							ScheduledTask:  res.Task,
							FallbackNotice: res.FallbackNotice,
						})
					}
					return st.writeJSON(cmd, res.Task)
				}
				if strings.TrimSpace(res.FallbackNotice) != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", res.FallbackNotice)
				}
				return writeScheduledTaskResult(cmd.OutOrStdout(), name, res.Task)
			})
		}
		root.AddCommand(c)
	}
	return root
}

func writeScheduledTaskResult(out io.Writer, action string, task *domain.ScheduledTask) error {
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
		return "webhook"
	default:
		return cmp.Or(string(s.Type), "-")
	}
}
