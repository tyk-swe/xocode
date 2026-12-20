# Secrets and 1Password

xocode keeps credentials out of thread transcripts and supports 1Password secret references (`op://...`) for agent secret requests, MCP servers, and external issue trackers.

## Masked secret requests

An agent asks for a token, password, or PIN with `request_secret`, which shows a masked card instead of a chat message. The answer never enters the thread history.

- With `delivery: "secretRef"`, xocode saves the value under `secrets` in its home and gives the agent a reference it can use in MCP server headers and environment variables.
- With `delivery: "file"`, the agent gets a private file that is deleted after 24 hours.

## 1Password references

Instead of pasting a raw value into a secret card, you can answer with a 1Password secret reference such as `op://vault/item/field` or `op://vault/item/section/field`. xocode then saves only the reference, never the value, and reads the value from 1Password each time it needs it (for example when a session starts an MCP server that uses it). A file delivery reads the value once to write the file.

You can also name a reference directly in `config.toml` for an MCP server using `secret_ref = "op://vault/item/field"`, or pipe an `op://` reference into `xocode project tracker linear` or `xocode project tracker jira`.

## Connect vs CLI

- **1Password Connect**: When `OP_CONNECT_HOST` and `OP_CONNECT_TOKEN` are set, xocode reads references from your 1Password Connect server and needs nothing else installed.
- **1Password CLI**: Otherwise xocode runs `op read` from the 1Password CLI, which uses a service account when `OP_SERVICE_ACCOUNT_TOKEN` is set and your signed-in 1Password app otherwise.

## Limits and security

- Names with characters other than letters, digits, spaces, `.`, `_`, and `-` have to be written as IDs.
- A read that takes longer than 45 seconds fails.
- Agents inherit xocode's environment, so they can use the same service account or Connect token themselves. Give it access only to the vaults you are comfortable exposing to agents.
