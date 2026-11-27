<!--
  Thanks for the PR. Keep it to one logical change.
  See CONTRIBUTING.md before you write anything large.
-->

## What this changes

<!-- One or two sentences. What was wrong or missing, and what it does now. -->

## How it was checked

<!-- The commands you ran and what they printed. -->

```sh
go test ./...
```

## Checklist

- [ ] A test covers the change, and I watched it fail before the fix
- [ ] `gofmt -l .` prints nothing
- [ ] `go vet ./...` and `go test ./... -race` pass
- [ ] No API keys, `GORO_MASTER_KEY` values, `*.pem`, or `*.db` in the diff or logs
- [ ] `CHANGELOG.md` has a line under `[Unreleased]` if a user would notice
