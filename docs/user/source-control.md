# Pull requests, checks and issues

xocode's pull request, check, and issue tools work across GitHub, GitLab, Bitbucket Cloud, Azure DevOps, and Forgejo (including Codeberg), plus external issue tracking in Linear and Jira Cloud. See [CLI reference](./cli.md#pull-requests-checks-and-issues) for all command synopses.

## Supported Git hosts

Tools run against the host of the project's `origin` remote, or the URL passed by the agent:

- **GitHub and GitHub Enterprise**: uses `gh` and its login.
- **GitLab, Bitbucket Cloud, Azure DevOps, and Forgejo (including Codeberg)**: uses their REST APIs directly, so nothing else needs to be installed.
- **Self-hosted instances**: a self-hosted GitLab or Forgejo instance is recognized by its version endpoint, and any other host stays on `gh`.

GitLab merge requests show as `!5`, the way GitLab writes them. Other hosts show `#5`.

## Host authentication

xocode never stores a host token. It reads tokens from the environment variables the host's own CLI uses, and only when they name the same host:

| Host | Environment variables |
| --- | --- |
| GitHub | `GH_TOKEN` or `GITHUB_TOKEN` (with `GH_HOST` and `GH_ENTERPRISE_TOKEN` for GitHub Enterprise Server) |
| GitLab | `GITLAB_TOKEN` with `GITLAB_HOST` (a bare host means `https://`; without `GITLAB_HOST`, the token is for `gitlab.com`) |
| Forgejo | `GITEA_TOKEN` with `GITEA_INSTANCE_URL` or `GITEA_CLI_HOST`, as `gt` reads them |
| Azure DevOps | `AZURE_DEVOPS_EXT_PAT` on `dev.azure.com`, as `az devops` reads it |
| Bitbucket Cloud | `BITBUCKET_TOKEN` (an API token or access token) |

Otherwise xocode asks Git's credential helper for the login it keeps for that host, which is available once you have pushed over HTTPS with a token. A token is only sent to the host it belongs to, and for Azure DevOps on `dev.azure.com` also to its identity service at `vssps.dev.azure.com` to look up a reviewer.

## Several GitHub accounts

When you have multiple GitHub accounts logged into `gh`, you can map hosts, owners, and repositories to `gh` usernames in `~/.xocode/config.toml` so xocode selects the right identity automatically without running `gh auth switch`:

```toml
[github.accounts.hosts]
"github.com" = "personal-dev"
"github.enterprise.local" = "corp-dev"

[github.accounts.owners]
acme-corp = "work-dev"
"github.enterprise.local/corp-org" = "corp-org-dev"

[github.accounts.repos]
"acme-corp/special-fork" = "contractor-dev"
"github.enterprise.local/corp-org/service" = "corp-service-dev"
```

You can also override the account for a single repository in its `xocode.toml`:

```toml
github_account = "work-dev"
```

Repository `github_account` overrides require trusting the repository's `xocode.toml` with `xocode project trust`. Account selection is case-insensitive and follows strict precedence from most specific to least specific: trusted `xocode.toml` `github_account`, exact repo (`host/owner/repo`, or `owner/repo` on `github.com`) in `config.toml`, owner (`host/owner`, or `owner` on `github.com`) in `config.toml`, `host` in `config.toml`, and finally the active `gh` login. When a rule matches, xocode resolves the token on demand via `gh auth token --hostname <host> --user <account>`, caches it briefly in memory, applies `GH_TOKEN` (and `GH_HOST` for GitHub Enterprise Server) to its own `gh` calls, and injects it into spawned coding agent sessions unless the provider's `[providers.<id>.env]` explicitly sets `GH_TOKEN`, `GITHUB_TOKEN`, `GH_ENTERPRISE_TOKEN`, or `GITHUB_ENTERPRISE_TOKEN`.

## Host capability limits

Actions a host cannot perform return `capability_denied` and explain why:

- **GitLab**: the project's merge method decides between a merge commit and a fast-forward, so a rebase merge is refused. An internal issue note needs at least the Planner role, since GitLab would otherwise post it publicly.
- **Bitbucket Cloud**: Bitbucket Cloud removed its issue tracker, so issue tools are refused there, and xocode does not read its CI logs or rerun its checks yet.
- **Forgejo**: xocode does not read CI logs or rerun checks yet, and Forgejo has no API to resolve a review thread.
- **Azure DevOps**: cannot return a pull request's diff or search pull requests by text, and only build policies can be rerun.
- **Bitbucket Data Center**: not supported yet.

## Linear and Jira Cloud issue trackers

A project can keep its issues in a Linear team or a Jira Cloud project instead of its Git host:

```bash
# List configured trackers and scopes
xocode project tracker list <project>

# Linear (reads a personal API key or op:// reference from stdin)
xocode project tracker linear <project> --team ENG

# Jira Cloud (reads an API token or op:// reference from stdin)
xocode project tracker jira <project> --site your-team.atlassian.net --project WEB --email you@example.com

# Remove one tracker binding or a single scope without affecting other trackers
xocode project tracker remove <project> --kind jira --site your-team.atlassian.net

# Remove all configured trackers and delete all stored tokens
xocode project tracker clear <project>
```

Jira API tokens created with scopes only work through Atlassian's gateway, which xocode does not use yet, so create one without scopes. Piping an `op://` reference instead stores only the reference, which is read from 1Password each time it is needed (see [Secrets and 1Password](./secrets.md)).

xocode checks the key or token against the team or project before saving anything, and stores it in its secrets folder, never in `config.toml` or the project settings. Clearing the tracker or removing the project deletes the stored token. Agents cannot change the tracker, and the project tools they get leave out the stored token's ID.

With a tracker set, `list_issues`, `read_issue`, `create_issue`, `comment_on_issue`, and `set_issue_state` work on that team or project, and `link_issue` takes keys like `ENG-123` and Linear or Jira issue URLs. Comments and state changes only go to issues in that team or project, and `read_issue` reads any issue the token can see. Pull requests and checks stay on the Git host.

`set_issue_state` takes a workflow state by name, or `open` and `closed`, which leave an issue alone when it is already open or closed. Jira descriptions and comments are converted between Markdown and Atlassian Document Format. A Linear or Jira issue has one assignee, and neither tracker takes internal comments from xocode, so those requests return `capability_denied`.

## Using PRs, reviews, guides, and issues from the CLI

Use `--project <id-or-path>` or `--thread <id>` to select the workspace. The default is the registered project for the current directory. Linked items and watches require a thread. PRs accept a number or URL. Issues accept a key or URL and use the project's configured tracker. All commands support `--json`.

CLI writes run without a confirmation prompt. Use `xocode pr show` to inspect the head SHA before approving, publishing inline comments, or merging. Those operations require `--head-sha` and reject a stale commit.

For a public review, pass a separate `--comment` JSON flag for each excerpt:

```bash
xocode pr review <pr> --verdict comment --head-sha <sha> \
  --comment '{"path":"README.md","line":6,"startLine":4,"side":"RIGHT","body":"Explain the default"}'
```

Use `LEFT` for the old side. For private feedback sent to the agent instead of the host, use `thread send --diff-comment` (see [Interactive TUI](./tui.md#prompt-context-and-private-feedback)).

`pr linked` includes derived stack order. `pr generate` starts a review guide, and `pr guide` reads it and reports whether the reviewed head changed. Use `nextCursor` to continue a search. If the host's result limit is reached, narrow the query.
