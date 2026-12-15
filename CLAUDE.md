# CLAUDE.md

Guidance for Claude Code when working in this repository.

## Commits and authorship

- Author and commit as the maintainer, not as Claude:
  ```bash
  git config user.name pcmerc
  git config user.email 7016277+pcmerc@users.noreply.github.com
  ```
- Do not add `Co-Authored-By: Claude` or `Claude-Session:` trailers to commit messages.

## In-app help must stay current

- `internal/server/ui/help.json` holds the user help (`#/help`) and admin help
  (`#/help/admin`). Whenever you add, change or remove a feature, update it in
  the same change: UI options, sidebar items, Activity/Side panel content, CLI commands,
  config keys, API routes, roles, audit events and security behaviour.
- `internal/server/help_test.go` fails when an API route, a config key, a CLI
  command, a sidebar item or a `helpLink(...)` target is missing from the help,
  or when the help describes one that no longer exists. Don't weaken these
  tests; fix the help.
- Also update README.md, docs and `harness.example.yaml` when behaviour or
  configuration changes.

## Web UI rules

- The UI (`internal/server/ui/`) is plain ES modules with no build step and a
  strict CSP. Build DOM with `el()` from `lib.js`; never use innerHTML-style
  sinks, inline scripts, inline styles or browser storage (a test enforces it).

## Releases

- To cut a release, bump `VERSION` (`X.Y.Z`, or `X.Y.Z-rc.N`) in its own pull
  request. Merging it makes `.github/workflows/tag-release.yml` tag the merge
  commit and start `release.yml`; don't push tags from a session.
  `scripts/check-version.sh` (run in CI) refuses a version that goes backwards.
