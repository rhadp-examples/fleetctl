# Agent Instructions

Fleet Control - Experiments with managing fleets of AutoSD devices

## Before You Code

Before making any changes, orient yourself:

1. **Read the ADRs and errata**, where they exist: the ADRs in `docs/adr/`,
   and the errata for what you build on (`docs/errata/NN_*.md` for the specs
   your change depends on or changes, plus the unnumbered project-wide ones).
   They record decisions the code alone does not show.
2. **Check git state:** `git log --oneline -20`, `git status --short --branch`.

Do not read the rest of `docs/` to orient yourself: the code is
authoritative, so open a reference doc only to update the section your change
makes wrong. A subagent working from a brief written by a session that did
these steps skips step 1.

Read only files tracked by git (`git ls-files`): what `.gitignore` excludes is
private notes and local secrets, not project material.

## Languages

- **Cloud and offboard components** (the fleet service `fleetd`, the CLI
  `fleetctl`, anything else that does not run on a device) are written in Go.
  The Go module is `github.com/rhadp/fleetctl`.
- **Onboard components** (everything that runs on an AutoSD device, in the
  host or in QM) are written in Rust. C or C++ is the fallback, only where
  Rust cannot do the job, for example a library with no usable Rust binding;
  say why in the change that introduces it.

## Repository Layout

This is a monorepo: the Go and the Rust components live side by side and are
equals. Whatever is set up for one (build, tests, lint, CI, documentation)
is set up for the other.

- The overall structure follows Go conventions: `go.mod` at the root,
  one directory per binary under `cmd/`, and packages that are not for
  import by other projects under `internal/`.
- The Rust components are one Cargo workspace, with its `Cargo.toml` at the
  root and one crate per directory under `crates/`.
- Both toolchains work from the root: `go build ./...` and `cargo build`
  build everything of their language, and neither needs the other
  installed.
- The root `Makefile` is the one entry point for both: each of its targets
  that builds, tests or lints covers the Go and the Rust components.

## Quality Commands

- `make check` is the one quality command. It runs the formatting check,
  the linter and the tests of every Go and every Rust component, and exits
  non-zero when any of them fails.
- Today it runs `gofmt -l .` (failing when it lists a file) and
  `go vet ./...`, then `go test ./... -count=1` at the same time as the Rust
  checks, which run one after the other: `cargo fmt --all --check`,
  `cargo clippy --workspace --all-targets -- -D warnings` and
  `cargo test --workspace`. Every later change that adds a language or a
  kind of check extends that target instead of adding another command.
- Run `make check` before every commit of code. A documentation-only change
  does not need it.

## Git Workflow

- Branch from `main` as `feature/<descriptive-name>`; never commit directly
  to `main`.
- Use conventional commits (`feat:`, `fix:`, `refactor:`, `docs:`, `test:`,
  `chore:`), and commit only the files the change concerns.
- No `Co-Authored-By` lines or other AI attribution in commits.
- When the change is done, push the branch to origin, merge it into `main`,
  push `main`, and switch back to `main`.

## Scope

One coherent change per session, with no unrelated "while here" fixes. Fix
broken behavior before adding new behavior.

## Documentation

- **PRDs** go in `docs/prd/`. How new ones are placed and named is not
  settled yet: ask before creating one.
- **ADRs** are `docs/adr/NN-imperative-verb-phrase.md`, where NN is the next
  number after the highest existing one, zero-padded to two digits (three
  past 99).
- **Other docs**, reference docs included, are `docs/{topic}.md`.
- When you change user-facing behavior, public APIs, configuration, or
  architecture, update the relevant docs in the same session.

## Documentation Freshness

After implementing any spec, you **must** update all affected documentation
before the session is considered complete. Outdated docs are treated as
regressions.

**When to update:** Every time a spec implementation adds, changes, or removes
any of the items listed below, update the corresponding document in the same
session — not as a follow-up task.

| What changed | Update |
|---|---|
| REST endpoints or the public API added/changed/removed | `docs/api.md` and regenerate `api/openapi.yaml` |
| CLI commands, subcommands, or flags added/changed/removed | `docs/cli.md` |
| Config keys or env vars added/changed | `docs/configuration.md` |
| Architecture, package layout, or data flow changed | `docs/architecture.md` and/or relevant ADR |
| Setup, quickstart, or project overview changed | `README.md` |

Do not write tests that check whether a doc or PRD exists or what it says.

Write the actual content, never "TODO" or "TBD". A doc listed above that does
not exist yet is created, not skipped; a repository without a REST API or CLI
keeps the file anyway and says in one line that it has none.

## Done Means

- The quality commands pass, once any are defined.
- The change is committed, merged and pushed as Git Workflow describes, and
  `git status` shows a clean working tree.
- You leave a brief handoff note: what was done, and what remains.
