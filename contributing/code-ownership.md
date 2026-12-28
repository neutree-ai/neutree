# Code Ownership

Every tracked file has exactly one owning unit. The rules live in [`.github/ownership.toml`](../.github/ownership.toml). [`.github/CODEOWNERS`](../.github/CODEOWNERS) is generated from them, and GitHub uses it to request reviewers.

## Units

Ownership has two axes.

- **Domain units** are vertical. A domain owns one user-facing capability across every layer: its types in `api/v1`, its DB tests, its API routes, its controllers, its data-plane adapters, its CLI commands, its E2E tests and its docs. A feature PR that crosses layers is reviewed by the owners of one domain.
- **Framework units** are horizontal. A framework unit owns only the skeleton of one layer: startup, base types, generic proxies, test harnesses. Code that serves one feature belongs to that feature's domain, even when it lives in a shared directory.

A file is assigned by what it does, not by the directory it is in. For example, `internal/cluster/component/metrics/` belongs to `observability`.

Framework owners also keep the conventions of their layer written down, so that patches in that layer are easy to review.

## Resolution

1. A framework unit wins over a domain unit.
2. Two framework units, or two domain units, matching one file is a conflict.
3. A file that matches no unit must be listed in `ignore`. `ignore` wins over all units: a mock inside a directory that a unit owns has no owner. The two rule files, `ownership.toml` and `CODEOWNERS`, are ignored: most PRs that add files edit them, and `ownership-check` verifies them.

### Why migrations have no owner

`db/migrations/` is ignored for these reasons:

- Most migrations contain the logic of one feature. They do not belong to the database framework unit.
- A rule per migration never requests the right reviewer. GitHub reads `CODEOWNERS` from the base branch, which has no rule for the migration that a PR adds. After the merge the migration does not change again.
- The feature code in the same PR already requests the domain owner.

If a PR contains only migrations, request the domain owner by hand. For a migration that changes shared database behavior, such as the RBAC core, request the `fw-db` owner by hand.

Patterns are root-anchored, a subset of CODEOWNERS syntax: `*` stays inside one directory, `**` crosses directories, and a trailing `/` means the whole directory. `exclude` removes files from a unit's patterns, so that another unit can own them. `[layers]` groups paths for the report matrix only and does not affect ownership.

`owners` are GitHub handles. GitHub requests a review from all of them, and one approval is enough. List the primary owner first.

## Commands

| Command | Use |
|---------|-----|
| `make check-ownership` | Fails on unowned files, conflicts, patterns that match no file, unknown keys, or a stale `CODEOWNERS`. CI and the pre-commit hook run it. |
| `make codeowners` | Regenerates `.github/CODEOWNERS` after you edit the rules. |
| `python3 scripts/codeowner/ownership.py explain <path>...` | Shows the unit and owners of a file, and every rule that matches it. |
| `python3 scripts/codeowner/ownership.py report --matrix` | Files and lines per unit, and lines per unit and layer. |
| `python3 scripts/codeowner/ownership.py html` | Writes `tmp/ownership.html` with owner candidates from recent git history. |

On every PR from a branch of this repository, the `Code owners comment` workflow posts one comment that lists the units, owners and files the PR touches, computed with the base branch's rules. It updates the same comment on each push. This shows which rule caused each review request. Files that only the PR's own rules cover are listed separately: GitHub does not request their owners, so request them by hand. The comment also says when GitHub requests nobody except the author.

The tool needs Python 3.11 or later and no packages.

## Maintenance

| Situation | Action |
|-----------|--------|
| You add a file that no rule matches | Add a pattern to its unit. Prefer a directory or a glob over a single file name. |
| You move, rename or delete files | Fix or remove the patterns that the check reports as matching no file. |
| A unit changes owners, or a unit is split or merged | Edit the unit in the rules. |

After each edit, run `make codeowners` and commit the rules and `CODEOWNERS` together. Do not edit `CODEOWNERS` by hand: the check fails on any difference.
