# AGENTS.md

## Principles

- Verify before fixing: reproduce a bug or confirm the code path is reachable before changing code.
- Keep changes surgical and scoped to one concern. Add a regression test for every bug fix.
- Preserve existing YAML config and package output compatibility by default. Deprecate via `deprecation` before removing fields or behavior.
- Prefer the standard library or existing dependencies over adding new ones. Any new dependency must use an allowed license (`MIT`, `Apache-2.0`, `BSD-3-Clause`, `BSD-2-Clause`, `ISC`, `MPL-2.0`).

## Commands

- Unit tests: `task test` (runs with `LC_ALL=C` and `-race`).
- Acceptance tests (Docker required): `task acceptance TEST_PATTERN="<pattern>"`. Acceptance tests run in the merge queue, not on PRs.
- Lint: `golangci-lint run` (see `.golangci.yml`).
- Format: `task fmt` (`gofumpt`).

## Generated Files

Do not hand-edit generated files:

- Config schema (`nfpm.go` changes): run `task schema:generate` and `task schema:validate` (updates `www/static/schema.json`).
- CLI reference (`cmd/` changes): run `task docs:generate` (updates `www/content/docs/cmd/*.md`).

## Acceptance Tests

Format-specific acceptance tests (`//go:build acceptance` in `acceptance_test.go`) require three wired parts:

1. `testdata/acceptance/<format>.<name>.yaml`
2. A matching stage in `testdata/acceptance/<format>.dockerfile`
3. `<name>` added to the matching `testNames` slice in `acceptance_test.go`

## Git

- Use Conventional Commits (`feat:`, `fix:`, `docs:`, `refactor:`, `test:`, `chore:`) with one logical change per commit.
- Sign off commits (`git commit -s`).
- Integrate upstream `main` with `git merge`, never `git rebase`.
