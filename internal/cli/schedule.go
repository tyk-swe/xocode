package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/scheduler"
)

func newScheduleCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{Use: "schedule", Short: "Manage scheduled tasks"}
	var flags workspaceFlags
	flags.bind(root)
	for _, name := range []string{"list", "show", "create", "edit", "enable", "disable", "run", "delete"} {
		var edit scheduler.Edit
		var when, at, zone string
		var days []int
		var fresh, bind, enabled bool
		c := &cobra.Command{Use: name + " <id>", Short: "Schedule " + name, Args: cobra.ExactArgs(1)}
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
				return st.writeJSON(cmd, res.Task)
			})
		}
		root.AddCommand(c)
	}
	return root
}
