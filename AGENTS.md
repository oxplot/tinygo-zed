# Repository Instructions

## Required validation

After every logical code or dependency change, run all of the following from
the repository root before considering the change complete:

```sh
go fix ./...
go vet ./...
go test ./...
```

Run `go fix` first because it may rewrite source files. Review any rewrite it
makes; do not accept unrelated or behavior-changing edits without justification.
If `go fix` changes files, the subsequent `go vet` and `go test` runs must
validate those exact files.

Do not report completion while any command fails. Fix the underlying problem
and rerun the complete sequence. If a command cannot run because of an external
blocker, report the blocker and the command's exact failure instead.
