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
  The Go module is `github.com/txsvc/fleetctl`.
- **Onboard components** (everything that runs on an AutoSD device, in the
  host or in QM) are written in Rust. C or C++ is the fallback, only where
  Rust cannot do the job, for example a library with no usable Rust binding;
  say why in the change that introduces it.

## Quality Commands

None are defined yet.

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

## Done Means

- The quality commands pass, once any are defined.
- The change is committed, merged and pushed as Git Workflow describes, and
  `git status` shows a clean working tree.
- You leave a brief handoff note: what was done, and what remains.
