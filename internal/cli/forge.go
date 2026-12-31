package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/tyk-swe/xocode/internal/client"
	"github.com/tyk-swe/xocode/internal/domain"
	"github.com/tyk-swe/xocode/internal/forge"
)

var prSubcommandShort = map[string]string{
	"search":       "Search pull requests",
	"show":         "Show pull request details",
	"checkout":     "Check out a pull request into a thread worktree",
	"create":       "Create a pull request",
	"update":       "Update a pull request",
	"review":       "Submit a pull request review",
	"comment":      "Comment on a pull request",
	"resolve":      "Resolve a pull request review thread",
	"unresolve":    "Reopen a pull request review thread",
	"merge":        "Merge a pull request",
	"merge-stack":  "Merge a pull request stack bottom-to-top",
	"rebase-stack": "Rebase remote stack branches bottom-to-top",
	"linked":       "List pull requests linked to a thread",
	"link":         "Link a pull request to a thread",
	"unlink":       "Unlink a pull request from a thread",
	"watch":        "Watch a pull request for updates",
	"unwatch":      "Stop watching a pull request",
	"guide":        "Show the review guide for a pull request",
	"generate":     "Generate a review guide for a pull request",
	"diff":         "Show the diff for a pull request",
	"checks":       "List checks for a pull request",
	"logs":         "Show check logs for a pull request",
	"rerun":        "Rerun checks for a pull request",
}

var issueSubcommandShort = map[string]string{
	"search":     "Search project issues",
	"show":       "Show issue details",
	"create":     "Create a project issue",
	"edit":       "Edit a project issue",
	"comment":    "Comment on a project issue",
	"transition": "Change the state of a project issue",
	"linked":     "List issues linked to a thread",
	"link":       "Link an issue to a thread",
	"unlink":     "Unlink an issue from a thread",
}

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
	root.AddCommand(checks, newPRCheckoutCmd(st, &flags))
	for _, name := range []string{"search", "show", "create", "update", "review", "comment", "resolve", "unresolve", "merge", "merge-stack", "rebase-stack", "linked", "link", "unlink", "watch", "unwatch", "guide", "generate", "diff", "checks", "logs", "rerun"} {
		var in forge.PRRequest
		var title, body, until string
		var ready bool
		var comments []string
		c := &cobra.Command{Use: name + " <number-or-url>", Short: prSubcommandShort[name], Args: cobra.ExactArgs(1)}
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
			f.StringVar(&in.Base, "base", "", "Target branch")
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
			f.BoolVar(&in.Draft, "draft", false, "Create a draft")
			f.BoolVar(&in.Generate, "generate", false, "Generate PR title and body from local diff")
		case "update":
			f.BoolVar(&ready, "ready", false, "Mark ready for review, or draft with --ready=false")
			f.StringVar(&in.State, "state", "", "Target state")
			f.StringSliceVar(&in.RemoveLabels, "remove-label", nil, "Labels to remove")
			f.StringSliceVar(&in.Reviewers, "reviewer", nil, "Request reviewers")
		case "review":
			f.StringVar(&in.Verdict, "verdict", "comment", "approve, request_changes or comment")
			f.StringArrayVar(&comments, "comment", nil, "Inline review JSON with path, side, line, optional startLine and body (repeatable)")
		case "merge", "merge-stack":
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
		if name == "review" || name == "merge" || name == "merge-stack" || name == "rebase-stack" {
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
				if err != nil && st.asJSON && (result.Outcome == "partial" || len(result.StackSteps) > 0) {
					return errors.Join(err, st.writeJSON(cmd, result))
				}
				if err != nil {
					if len(result.StackSteps) > 0 {
						_ = writePRResult(st, cmd, name, result)
					}
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, result)
				}
				return writePRResult(st, cmd, name, result)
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

func newPRCheckoutCmd(st *rootState, flags *workspaceFlags) *cobra.Command {
	var title, branch string
	var forceSync bool
	cmd := &cobra.Command{
		Use:   "checkout <number-or-url>",
		Short: prSubcommandShort["checkout"],
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return st.withClient(cmd, func(ctx context.Context, a *client.Client) error {
				target, err := flags.resolve(ctx, a)
				if err != nil {
					return err
				}
				res, err := a.CheckoutPullRequest(ctx, forge.PRCheckoutRequest{
					Target:    target,
					PR:        args[0],
					Title:     title,
					Branch:    branch,
					ForceSync: forceSync,
				})
				if err != nil {
					return err
				}
				if st.asJSON {
					return st.writeJSON(cmd, res)
				}
				verb := "Checked out"
				if res.Refreshed {
					verb = "Refreshed"
				}
				out := cmd.OutOrStdout()
				fmt.Fprintf(out, "%s PR %s (%s)\n", verb, forge.PullRequestRef(res.PRURL, res.PRNumber), res.PRURL)
				fmt.Fprintf(out, "Thread: %s\n", res.ThreadID)
				fmt.Fprintf(out, "Worktree: %s\n", res.WorktreePath)
				fmt.Fprintf(out, "Branch: %s\n", res.Branch)
				if res.Upstream != "" {
					fmt.Fprintf(out, "Upstream: %s\n", res.Upstream)
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&title, "title", "", "Custom title for the created thread")
	cmd.Flags().StringVar(&branch, "branch", "", "Local branch name to check out")
	cmd.Flags().BoolVar(&forceSync, "force-sync", false, "Reset a clean PR worktree to the fetched remote head even if local commits exist")
	return cmd
}

func writePRResult(st *rootState, cmd *cobra.Command, action string, result forge.PRResult) error {
	out := cmd.OutOrStdout()
	switch action {
	case "search":
		paginationHint(cmd.ErrOrStderr(), result.Next, result.Truncated)
		return writeList(st, cmd, result.Items, "No pull requests", "PR\tSTATE\tTITLE\tURL", func(w io.Writer, p forge.PullRequestSummary) {
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\n", p.Number, p.State, p.Title, p.URL)
		})
	case "diff":
		if result.PR != nil {
			fmt.Fprint(out, result.PR.DiffPatch)
		}
		return nil
	case "logs":
		if len(result.Logs) == 0 {
			fmt.Fprintln(out, "No check logs")
			return nil
		}
		for _, entry := range result.Logs {
			fmt.Fprintln(out, entry.Name)
			if entry.Log != nil {
				fmt.Fprintln(out, *entry.Log)
			}
			if entry.Detail != nil {
				fmt.Fprintln(out, *entry.Detail)
			}
		}
		return nil
	case "show":
		paginationHint(cmd.ErrOrStderr(), result.Next, result.Truncated)
		return writePRDetails(out, result.PR)
	case "checks":
		paginationHint(cmd.ErrOrStderr(), result.Next, result.Truncated)
		var runs []forge.PullRequestCheck
		if result.PR != nil {
			runs = result.PR.CheckRuns
		}
		return writeList(st, cmd, runs, "No checks", "CHECK\tSTATUS\tCONCLUSION\tURL", func(w io.Writer, c forge.PullRequestCheck) {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", c.Name, c.Status, valueOrDash(c.Conclusion), valueOrDash(c.URL))
		})
	case "rerun":
		return writeList(st, cmd, result.Reruns, "No checks rerun", "CHECK\tRERUN\tDETAIL", func(w io.Writer, r forge.RerunCheckEntry) {
			detail := "-"
			if r.Detail != nil && strings.TrimSpace(*r.Detail) != "" {
				detail = *r.Detail
			}
			fmt.Fprintf(w, "%s\t%t\t%s\n", r.Name, r.Rerun, detail)
		})
	case "linked":
		if err := writeList(st, cmd, result.Linked, "No linked pull requests", "PR\tSTATE\tWATCHING\tBRANCHES\tTITLE\tURL", func(w io.Writer, p domain.ThreadLinkedPullRequest) {
			state := "-"
			if p.State != nil {
				state = string(*p.State)
			}
			watching := "no"
			if p.Watching {
				watching = cmp.Or(string(p.WatchUntil), "yes")
			}
			branches := "-"
			if p.HeadBranch != "" || p.BaseBranch != "" {
				branches = p.HeadBranch + "->" + p.BaseBranch
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", forge.PullRequestRef(p.URL, p.Number), state, watching, branches, valueOrDash(p.Title), valueOrDash(p.URL))
		}); err != nil {
			return err
		}
		if len(result.Chains) > 0 {
			fmt.Fprintln(out, "\nStacks:")
			for _, chain := range result.Chains {
				nums := make([]string, len(chain.Numbers))
				for i, n := range chain.Numbers {
					at := slices.IndexFunc(result.Linked, func(p domain.ThreadLinkedPullRequest) bool {
						return p.Number == n && p.Repository == chain.Repository && p.Host == chain.Host
					})
					url := ""
					if at >= 0 {
						url = result.Linked[at].URL
					}
					nums[i] = forge.PullRequestRef(url, n)
				}
				fmt.Fprintf(out, "  %s: %s\n", chain.Repository, strings.Join(nums, " -> "))
			}
		}
		return nil
	case "guide":
		return writePRGuide(out, result)
	case "create":
		if result.Outcome == "existing" {
			fmt.Fprintf(out, "Pull request already exists: %s\n", result.URL)
			return nil
		}
		fmt.Fprintf(out, "Created pull request: %s\n", result.URL)
		return nil
	case "update":
		fmt.Fprintf(out, "Updated pull request: %s\n", result.URL)
		return nil
	case "review":
		fmt.Fprintf(out, "Submitted review on %s\n", result.URL)
		return nil
	case "comment":
		fmt.Fprintf(out, "Posted comment on %s\n", result.URL)
		return nil
	case "resolve":
		fmt.Fprintf(out, "Resolved review thread on %s\n", result.URL)
		return nil
	case "unresolve":
		fmt.Fprintf(out, "Reopened review thread on %s\n", result.URL)
		return nil
	case "merge":
		fmt.Fprintf(out, "Merge pull request %s (%s)\n", result.URL, cmp.Or(result.Outcome, "submitted"))
		return nil
	case "merge-stack", "rebase-stack":
		return writeList(st, cmd, result.StackSteps, "No stack layers processed", "PR\tBRANCHES\tSTATUS\tDETAIL", func(w io.Writer, s forge.StackStep) {
			branches := "-"
			if s.HeadBranch != "" || s.BaseBranch != "" {
				branches = valueOrDash(s.HeadBranch) + "->" + valueOrDash(s.BaseBranch)
			}
			detail := s.Detail
			if s.Retargeted != "" {
				if detail != "" {
					detail += "; "
				}
				detail += "retargeted to " + s.Retargeted
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", forge.PullRequestRef(s.URL, s.Number), branches, s.Status, valueOrDash(detail))
		})
	case "link":
		if result.Outcome == "already linked" {
			fmt.Fprintf(out, "Pull request already linked: %s\n", result.URL)
			return nil
		}
		fmt.Fprintf(out, "Linked pull request: %s\n", result.URL)
		return nil
	case "unlink":
		if result.Outcome == "not linked" {
			fmt.Fprintf(out, "Pull request was not linked: %s\n", result.URL)
			return nil
		}
		fmt.Fprintf(out, "Unlinked pull request: %s\n", result.URL)
		return nil
	case "watch":
		if len(result.Linked) > 0 && result.Linked[0].WatchUntil != "" {
			fmt.Fprintf(out, "Watching pull request %s (until %s)\n", result.URL, result.Linked[0].WatchUntil)
			return nil
		}
		fmt.Fprintf(out, "Watching pull request: %s\n", result.URL)
		return nil
	case "unwatch":
		fmt.Fprintf(out, "Stopped watching pull request: %s\n", result.URL)
		return nil
	case "generate":
		if strings.TrimSpace(result.FallbackNotice) != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", result.FallbackNotice)
		}
		fmt.Fprintf(out, "Review guide for %s: %s\n", result.URL, cmp.Or(result.Outcome, "started"))
		return nil
	default:
		fmt.Fprintf(out, "%s %s\n", cmp.Or(result.Outcome, action), result.URL)
		return nil
	}
}

func writePRDetails(out io.Writer, pr *forge.PullRequestReadResult) error {
	if pr == nil {
		fmt.Fprintln(out, "No pull request details returned.")
		return nil
	}
	state := string(pr.State)
	if pr.IsDraft {
		state += " (draft)"
	}
	fmt.Fprintf(out, "%s %s [%s]\n", forge.PullRequestRef(pr.URL, pr.Number), pr.Title, cmp.Or(state, "-"))
	if pr.URL != "" {
		fmt.Fprintf(out, "URL:           %s\n", pr.URL)
	}
	if pr.Author != "" {
		fmt.Fprintf(out, "Author:        %s\n", pr.Author)
	}
	if pr.HeadBranch != "" || pr.BaseBranch != "" {
		fmt.Fprintf(out, "Branches:      %s -> %s\n", valueOrDash(pr.HeadBranch), valueOrDash(pr.BaseBranch))
	}
	if pr.HeadSHA != "" {
		fmt.Fprintf(out, "Head SHA:      %s\n", pr.HeadSHA)
	}
	if pr.Mergeability != "" {
		fmt.Fprintf(out, "Mergeability:  %s\n", pr.Mergeability)
	}
	if pr.AutoMergeEnabled != nil {
		fmt.Fprintf(out, "Auto-merge:    %t\n", *pr.AutoMergeEnabled)
	}
	if pr.ReviewDecision != "" {
		fmt.Fprintf(out, "Review:        %s\n", pr.ReviewDecision)
	}
	checkLine := fmt.Sprintf("%d passed, %d pending, %d failed", pr.ChecksPassed, pr.ChecksPending, len(pr.ChecksFailed))
	if len(pr.ChecksFailed) > 0 {
		checkLine += " (" + strings.Join(pr.ChecksFailed, ", ") + ")"
	}
	fmt.Fprintf(out, "Checks:        %s\n", checkLine)
	if pr.UnresolvedThreads > 0 {
		fmt.Fprintf(out, "Unresolved:    %d review threads\n", pr.UnresolvedThreads)
	}
	if strings.TrimSpace(pr.Body) != "" {
		fmt.Fprintf(out, "\n%s\n", strings.TrimSpace(pr.Body))
	}
	if len(pr.Comments) > 0 {
		fmt.Fprintf(out, "\nComments (%d):\n", len(pr.Comments))
		for _, c := range pr.Comments {
			author := cmp.Or(c.Author, "unknown")
			fmt.Fprintf(out, "  - %s (%s): %s\n", author, valueOrDash(c.CreatedAt), truncateText(strings.TrimSpace(c.Body), 160))
		}
	}
	if len(pr.ReviewThreads) > 0 {
		fmt.Fprintf(out, "\nReview Threads (%d):\n", len(pr.ReviewThreads))
		for _, rt := range pr.ReviewThreads {
			status := "open"
			if rt.IsResolved {
				status = "resolved"
			}
			loc := rt.Path
			if rt.Line != nil {
				loc = fmt.Sprintf("%s:%d", rt.Path, *rt.Line)
			}
			fmt.Fprintf(out, "  - [%s] %s (%s)\n", status, valueOrDash(loc), rt.ID)
			for _, c := range rt.Comments {
				fmt.Fprintf(out, "      %s: %s\n", cmp.Or(c.Author, "unknown"), truncateText(strings.TrimSpace(c.Body), 140))
			}
		}
	}
	if pr.DiffPatch != "" {
		fmt.Fprintf(out, "\nDiff:\n%s", pr.DiffPatch)
	}
	return nil
}

func writePRGuide(out io.Writer, result forge.PRResult) error {
	if result.Guide == nil || (result.Guide.Guide == nil && result.Guide.Run == nil) {
		fmt.Fprintf(out, "No review guide available for %s\n", result.URL)
		return nil
	}
	fmt.Fprintf(out, "Pull Request:  %s\n", cmp.Or(result.URL, fmt.Sprintf("#%d", result.Guide.Number)))
	if result.Head != "" {
		fmt.Fprintf(out, "Current Head:  %s\n", result.Head)
	}
	if result.Stale {
		fmt.Fprintln(out, "Status:        stale")
	}
	if result.Guide.Run != nil {
		line := result.Guide.Run.Status
		if result.Guide.Run.Error != "" {
			line += " (" + result.Guide.Run.Error + ")"
		}
		fmt.Fprintf(out, "Run:           %s\n", line)
	}
	if g := result.Guide.Guide; g != nil {
		if strings.TrimSpace(g.Summary) != "" {
			fmt.Fprintf(out, "\n%s\n", strings.TrimSpace(g.Summary))
		}
		for _, s := range g.Sections {
			fmt.Fprintf(out, "\n## %s\n%s\n", s.Title, strings.TrimSpace(s.Summary))
			if len(s.Files) > 0 {
				fmt.Fprintf(out, "Files: %s\n", strings.Join(s.Files, ", "))
			}
		}
	}
	return nil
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
	for _, name := range []string{"search", "show", "create", "edit", "comment", "transition", "linked", "link", "unlink"} {
		var in forge.IssueRequest
		c := &cobra.Command{Use: name + " <key-or-url>", Short: issueSubcommandShort[name], Args: cobra.ExactArgs(1)}
		f := c.Flags()
		if name != "linked" && name != "unlink" {
			f.StringVar(&in.Tracker, "tracker", "", "Target tracker (e.g. git, linear, jira)")
			f.StringVar(&in.Scope, "scope", "", "Target tracker scope (e.g. ENG, INFRA, WEB)")
		}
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
		case "edit":
			c.Aliases = []string{"update"}
			f.StringVar(&in.Title, "title", "", "New issue title")
			f.StringVar(&in.Body, "body", "", "New issue description")
			f.StringSliceVar(&in.Labels, "label", nil, "Replace issue labels")
			f.StringSliceVar(&in.Assignees, "assignee", nil, "Replace issue assignees")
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
				if name == "edit" {
					var update forge.UpdateIssueInput
					if cmd.Flags().Changed("title") {
						title := in.Title
						update.Title = &title
					}
					if cmd.Flags().Changed("body") {
						body := in.Body
						update.Body = &body
					}
					if cmd.Flags().Changed("label") {
						labels := append([]string{}, in.Labels...)
						update.Labels = &labels
					}
					if cmd.Flags().Changed("assignee") {
						assignees := append([]string{}, in.Assignees...)
						update.Assignees = &assignees
					}
					req.Update = &update
				}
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
				if st.asJSON {
					return st.writeJSON(cmd, result)
				}
				return writeIssueResult(st, cmd, name, result)
			})
		}
		root.AddCommand(c)
	}
	return root
}

func writeIssueResult(st *rootState, cmd *cobra.Command, action string, result forge.IssueResult) error {
	out := cmd.OutOrStdout()
	switch action {
	case "search":
		paginationHint(cmd.ErrOrStderr(), result.Next, result.Truncated)
		return writeList(st, cmd, result.Items, "No issues", "KEY\tSTATE\tTITLE\tURL", func(w io.Writer, p forge.IssueItem) {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", p.Key, p.State, p.Title, p.URL)
		})
	case "show":
		return writeIssueDetails(out, result.Issue)
	case "create":
		if result.Issue == nil {
			fmt.Fprintln(out, "Created issue")
			return nil
		}
		fmt.Fprintf(out, "Created issue %s: %s (%s)\n", result.Issue.Key, result.Issue.Title, valueOrDash(result.Issue.URL))
		return nil
	case "edit":
		if result.Issue == nil {
			fmt.Fprintln(out, "Updated issue")
			return nil
		}
		fmt.Fprintf(out, "Updated issue %s: %s (%s)\n", result.Issue.Key, result.Issue.Title, valueOrDash(result.Issue.URL))
		return nil
	case "comment":
		if result.Issue == nil {
			fmt.Fprintln(out, "Commented on issue")
			return nil
		}
		fmt.Fprintf(out, "Commented on issue %s (%s)\n", result.Issue.Key, valueOrDash(result.Issue.URL))
		return nil
	case "transition":
		if result.Issue == nil {
			fmt.Fprintln(out, "Updated issue state")
			return nil
		}
		fmt.Fprintf(out, "Updated issue %s state to %s (%s)\n", result.Issue.Key, valueOrDash(result.Issue.State), valueOrDash(result.Issue.URL))
		return nil
	case "linked":
		return writeList(st, cmd, result.Linked, "No linked issues", "KEY\tSTATE\tTITLE\tURL", func(w io.Writer, l domain.ThreadLinkedIssue) {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", l.Key, valueOrDash(l.State), valueOrDash(l.Title), valueOrDash(l.URL))
		})
	case "link":
		if result.Outcome == "already linked" {
			fmt.Fprintln(out, "Issue already linked")
			return nil
		}
		if len(result.Linked) > 0 {
			l := result.Linked[0]
			fmt.Fprintf(out, "Linked issue %s (%s)\n", cmp.Or(l.Key, l.URL), valueOrDash(l.URL))
			return nil
		}
		fmt.Fprintln(out, "Linked issue")
		return nil
	case "unlink":
		fmt.Fprintln(out, "Unlinked issue")
		return nil
	default:
		fmt.Fprintf(out, "%s\n", cmp.Or(result.Outcome, action))
		return nil
	}
}

func writeIssueDetails(out io.Writer, item *forge.IssueItem) error {
	if item == nil {
		fmt.Fprintln(out, "No issue details returned.")
		return nil
	}
	fmt.Fprintf(out, "%s: %s [%s]\n", item.Key, item.Title, valueOrDash(item.State))
	if item.URL != "" {
		fmt.Fprintf(out, "URL:        %s\n", item.URL)
	}
	if len(item.Labels) > 0 {
		fmt.Fprintf(out, "Labels:     %s\n", strings.Join(item.Labels, ", "))
	}
	if len(item.Assignees) > 0 {
		fmt.Fprintf(out, "Assignees:  %s\n", strings.Join(item.Assignees, ", "))
	}
	if item.UpdatedAt != "" {
		fmt.Fprintf(out, "Updated:    %s\n", item.UpdatedAt)
	}
	if strings.TrimSpace(item.Body) != "" {
		fmt.Fprintf(out, "\n%s\n", strings.TrimSpace(item.Body))
	}
	return nil
}
