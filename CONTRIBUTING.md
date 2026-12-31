# Contributing

Thank you for contributing to xocode. See the [development runbook](./docs/operations/00_development.md) for prerequisites, isolated dev setup, and local SQLite migration notes, the [release runbook](./docs/operations/01_releases.md) for how versions ship, and [Architecture](./docs/internals/01_architecture.md) for package boundaries and invariants.

## Verification commands

Run these checks from the repository root before opening a pull request:

| Command | Purpose |
| --- | --- |
| `gofmt -l cmd internal` | Check Go formatting without modifying files |
| `go vet ./...` | Run Go static checks across all packages |
| `go test -race -count=1 ./...` | Run the full test suite with the race detector and no cache |
| `go build -o xocode ./cmd/xocode` | Build the local `xocode` binary |
| `GOOS=darwin GOARCH=arm64 go build ./...` | Cross-compile check for macOS arm64 |
| `GOOS=windows GOARCH=amd64 go build ./...` | Cross-compile check for Windows amd64 |

## Tests and pull requests

Keep package boundaries clean and place feature logic next to its owning package. Follow the testing guidelines in [Testing](./docs/internals/04_testing.md): isolate filesystem and Git state with `t.TempDir()`, run cleanly under `-race`, assert observable behavior rather than internal structure, and include a focused regression test in the existing mapped test file for every bug fix.

Use conventional commit subjects (for example `feat: ...`, `fix: ...`, `refactor: ...`) and name agent-created branches `tyk-{name}` without `/` in the branch name. Follow the [PR template](.github/PULL_REQUEST_TEMPLATE.md) and describe the problem, the resulting behavior, and the direct CLI or TUI validation performed.

## Licensing and contributor agreement

All contributions to xocode are accepted under the [Contributor License Agreement](CLA.md). You retain copyright ownership of your contributions and grant xocode Maintainers (`tyk-swe`) a perpetual, irrevocable copyright and patent license that includes the right to sublicense and relicense contributions under alternative open-source, source-available, or commercial licenses.

Before opening a pull request, read [CLA.md](CLA.md) and confirm acceptance in the [PR template](.github/PULL_REQUEST_TEMPLATE.md). If you contribute as part of your employment or on behalf of an organization, make sure you have authority to grant those rights. Do not include third-party code or data unless its license is explicitly documented and compatible with the dependency policy below. See [LICENSING.md](LICENSING.md) for the full scope of `AGPL-3.0-only` and [NOTICE](NOTICE) for third-party attribution, including the MIT notice for T3 Code (`Copyright (c) 2026 T3 Tools Inc.`).

## Dependency policy

Use current stable Go dependencies and update them with `go get` followed by `go mod tidy`, committing both `go.mod` and `go.sum`. Third-party Go dependencies compiled into the binary must use permissive or weak file-level copyleft licenses (`Apache-2.0`, `BSD-2-Clause`, `BSD-3-Clause`, `ISC`, `MIT`, `MPL-2.0`, `Unicode-DFS-2016`, `Unicode-3.0`). Third-party strong-copyleft dependencies (such as AGPL, GPL, or LGPL) are disallowed so the repository remains eligible for future relicensing and commercial licensing.

## Security and community

Report suspected vulnerabilities privately under the [security policy](SECURITY.md) rather than opening a public issue or pull request. Participation follows the [Code of Conduct](CODE_OF_CONDUCT.md).
