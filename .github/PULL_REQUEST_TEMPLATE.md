## Change

<!-- Explain the problem and resulting behavior. -->

## Contributor License Agreement

- [ ] I have read and agree to the [Contributor License Agreement](https://github.com/tyk-swe/xocode/blob/main/CLA.md), including that the project owner may relicense or commercially license my contribution, and I am legally authorized to submit this change

## Validation

- [ ] `gofmt -l cmd internal` produces no output and `go vet ./...` passes
- [ ] `go test -race -count=1 ./...` passes
- [ ] New or changed tests assert behavior only, pin no outside fact without a cited source and date, and bug fixes carry a regression test in the existing mapped test file
- [ ] Ran the affected CLI or TUI behavior directly and recorded the command and output
- [ ] New SQLite schema migrations are forward-only and sequential
