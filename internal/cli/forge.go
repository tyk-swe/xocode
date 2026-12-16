package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

type workspaceFlags struct{ project, thread string }

func (f *workspaceFlags) bind(c *cobra.Command) {
	c.PersistentFlags().StringVar(&f.project, "project", "", "Project ID, path or title (default current project)")
	c.PersistentFlags().StringVar(&f.thread, "thread", "", "Use a thread's workspace and links")
	c.MarkFlagsMutuallyExclusive("project", "thread")
}

func (f workspaceFlags) resolve(ctx context.Context, a *client.Client) (domain.WorkspaceTarget, error) {
	if f.thread != "" {
		id, err := resolveThreadID(ctx, a, f.thread)
		return domain.WorkspaceTarget{ThreadID: id}, err
	}
	p, err := resolveProjectForFlag(ctx, a, f.project, false)
	return domain.WorkspaceTarget{ProjectID: p.ID}, err
}

func listFlags(c *cobra.Command, opts *forge.ListOptions, search bool) {
	f := c.Flags()
	f.IntVar(&opts.Cursor, "cursor", 0, "Continue at nextCursor")
	f.IntVar(&opts.Limit, "limit", 30, "Page size (up to 100)")
	if search {
		f.StringVar(&opts.Query, "query", "", "Search terms")
		f.StringVar(&opts.State, "state", "", "Filter by state")
	}
}

func newPRCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{Use: "pr", Short: "Review and manage pull requests"}
	var flags workspaceFlags
	flags.bind(root)
	checks := &cobra.Command{Use: "checks", Short: "Inspect check results, logs and reruns"}
	root.AddCommand(checks)
	for _, name := range []string{"search", "show", "create", "update", "review", "comment", "resolve", "unresolve", "merge", "linked", "link", "unlink", "watch", "unwatch", "guide", "generate", "diff", "checks", "logs", "rerun"} {
		var in forge.PRRequest
		var title, body, until string
		var ready bool
		var comments []string
		c := &cobra.Command{Use: name + " <number-or-url>", Short: "Pull request " + name, Args: cobra.ExactArgs(1)}
		switch name {
		case "create", "linked":
			c.Use, c.Args = name, cobra.NoArgs
		case "search":
			c.Use, c.Args = "search [query]", cobra.MaximumNArgs(1)
			c.Aliases = []string{"list"}
		case "show":
			c.Aliases = []string{"read", "inspect"}
		}
		f := c.Flags()
		if name == "search" || name == "show" || name == "checks" {
			listFlags(c, &in.ListOptions, name == "search")
		}
		if name == "create" || name == "update" {
			f.StringVar(&title, "title", "", "PR title")
			f.StringSliceVar(&in.Labels, "label", nil, "Labels to add")
		}
		if name == "create" || name == "update" || name == "review" || name == "comment" || name == "resolve" {
			f.StringVar(&body, "body", "", "Body text")
		}
		switch name {
		case "show":
			f.StringSliceVar(&in.Include, "include", nil, "Include body, comments, threads or diff")
		case "create":
			f.StringVar(&in.Head, "head", "", "Source branch")
			f.StringVar(&in.Base, "base", "", "Target branch")
			f.BoolVar(&in.Draft, "draft", false, "Create a draft")
		case "update":
			f.BoolVar(&ready, "ready", false, "Mark ready for review, or draft with --ready=false")
			f.StringVar(&in.State, "state", "", "Target state")
			f.StringSliceVar(&in.RemoveLabels, "remove-label", nil, "Labels to remove")
			f.StringSliceVar(&in.Reviewers, "reviewer", nil, "Request reviewers")
		case "review":
			f.StringVar(&in.Verdict, "verdict", "comment", "approve, request_changes or comment")
			f.StringArrayVar(&comments, "comment", nil, "Inline review JSON with path, side, line, optional startLine and body (repeatable)")
		case "merge":
			f.StringVar(&in.Method, "method", "", "Merge method")
			f.BoolVar(&in.Auto, "auto", false, "Enable auto merge")
		case "resolve", "unresolve", "comment":
			f.StringVar(&in.ReviewThread, "review-thread", "", "Review conversation ID")
		case "watch":
			f.StringVar(&until, "until", "checks", "Watch until checks or merged")
		case "logs", "rerun":
			f.StringVar(&in.Check, "check", "", "Check name")
		}
		if name == "logs" {
			f.IntVar(&in.Tail, "tail", 200, "Number of log lines")
		}
		if name == "review" || name == "merge" {
			f.StringVar(&in.ExpectedHeadSHA, "head-sha", "", "Full reviewed commit SHA")
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				req := in
				req.Target, req.Action, req.Until = target, name, domain.PullRequestWatchUntil(until)
				if len(args) > 0 {
					if name == "search" {
						req.Query = args[0]
					} else {
						req.PR = args[0]
					}
				}
				if f.Changed("body") {
					req.Body = &body
				}
				if f.Changed("title") {
					req.Title = &title
				}
				if f.Changed("ready") {
					req.Ready = &ready
				}
				for _, raw := range comments {
					var line forge.ReviewLineComment
					if err := json.Unmarshal([]byte(raw), &line); err != nil {
						return err
					}
					if line.Path == "" || line.Line < 1 || strings.TrimSpace(line.Body) == "" {
						return fmt.Errorf("inline comments need path, line and body")
					}
					req.Comments = append(req.Comments, line)
				}
				result, err := a.PullRequest(ctx, req)
				if err != nil && st.asJSON && result.Outcome == "partial" {
					return errors.Join(err, st.writeJSON(cmd, result))
				}
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, result)
				}
				if name == "search" {
					paginationHint(cmd.ErrOrStderr(), result.Next, result.Truncated)
					return writeList(st, cmd, result.Items, "No pull requests", "PR\tSTATE\tTITLE\tURL", func(out io.Writer, p forge.PullRequestSummary) {
						fmt.Fprintf(out, "%d\t%s\t%s\t%s\n", p.Number, p.State, p.Title, p.URL)
					})
				}
				if name == "diff" {
					fmt.Fprint(cmd.OutOrStdout(), result.PR.DiffPatch)
					return nil
				}
				if name == "logs" {
					for _, log := range result.Logs {
						fmt.Fprintln(cmd.OutOrStdout(), log.Name)
						if log.Log != nil {
							fmt.Fprintln(cmd.OutOrStdout(), *log.Log)
						}
						if log.Detail != nil {
							fmt.Fprintln(cmd.OutOrStdout(), *log.Detail)
						}
					}
					return nil
				}
				return st.writeJSON(cmd, result)
			})
		}
		switch name {
		case "checks":
			c.Use = "list <number-or-url>"
			c.Aliases = []string{"show"}
			checks.AddCommand(c)
		case "logs", "rerun":
			checks.AddCommand(c)
		default:
			root.AddCommand(c)
		}
	}
	return root
}

func paginationHint(out io.Writer, next *int, truncated bool) {
	if next != nil {
		fmt.Fprintf(out, "More results with --cursor %d\n", *next)
	} else if truncated {
		fmt.Fprintln(out, "Narrow the search to see more results")
	}
}

func newIssueCmd(st *rootState) *cobra.Command {
	root := &cobra.Command{Use: "issue", Short: "Manage project issues"}
	var flags workspaceFlags
	flags.bind(root)
	for _, name := range []string{"search", "show", "create", "comment", "transition", "linked", "link", "unlink"} {
		var in forge.IssueRequest
		c := &cobra.Command{Use: name + " <key-or-url>", Short: "Issue " + name, Args: cobra.ExactArgs(1)}
		f := c.Flags()
		switch name {
		case "search":
			c.Use, c.Args = "search [query]", cobra.MaximumNArgs(1)
			c.Aliases = []string{"list"}
			listFlags(c, &in.ListOptions, true)
		case "show":
			c.Aliases = []string{"read", "inspect"}
		case "create":
			c.Use, c.Args = name, cobra.NoArgs
			f.StringVar(&in.Title, "title", "", "Issue title")
			f.StringVar(&in.Body, "body", "", "Issue description")
			f.StringSliceVar(&in.Labels, "label", nil, "Labels")
			f.StringSliceVar(&in.Assignees, "assignee", nil, "Assignees")
		case "comment":
			f.StringVar(&in.Body, "body", "", "Comment text")
			f.BoolVar(&in.Internal, "internal", false, "Post an internal note on supported trackers")
		case "transition":
			f.StringVar(&in.State, "state", "", "New state")
		case "linked":
			c.Use, c.Args = name, cobra.NoArgs
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				req := in
				req.Target, req.Action = target, name
				if len(args) > 0 {
					if name == "search" {
						req.Query = args[0]
					} else {
						req.Issue = args[0]
					}
				}
				result, err := a.Issue(ctx, req)
				if err != nil {
					return err
				}
				if !st.asJSON && name == "search" {
					paginationHint(cmd.ErrOrStderr(), result.Next, result.Truncated)
					return writeList(st, cmd, result.Items, "No issues", "KEY\tSTATE\tTITLE\tURL", func(out io.Writer, p forge.IssueItem) {
						fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", p.Key, p.State, p.Title, p.URL)
					})
				}
				return st.writeJSON(cmd, result)
			})
		}
		root.AddCommand(c)
	}
	return root
}
