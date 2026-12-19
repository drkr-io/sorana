# Issue tracker: GitHub

Issues and specs for this repo live as GitHub issues on [`drkr-io/sorana`](https://github.com/drkr-io/sorana). Use the [`gh`](https://cli.github.com) CLI for all operations.

## Conventions

- **Create an issue**: `gh issue create --title "..." --body "..."`. Use a heredoc for multi-line bodies, or `--body-file -` to read the body from stdin.
- **Read an issue**: `gh issue view <number> --comments`. Use `--json title,body,labels,comments,state` for machine-readable output.
- **List issues**: `gh issue list --json number,title,labels,assignees,state` with appropriate `--label` filters.
- **Comment on an issue**: `gh issue comment <number> --body "..."`.
- **Apply / remove labels**: `gh issue edit <number> --add-label "..."` / `--remove-label "..."`. Multiple labels can be comma-separated or by repeating the flag.
- **Close**: `gh issue close <number> --comment "..."`. Use `--reason "not planned"` for `wontfix`.
- **Pull requests**: `gh pr create`, `gh pr view`, `gh pr comment`, `gh pr edit`, `gh pr close`, the same shape as the `gh issue` commands.

Infer the repo from `git remote -v`; `gh` does this automatically when run inside a clone. Outside a clone, pass `--repo drkr-io/sorana`. If `gh` is not authenticated, run `gh auth login`.

## Pull requests as a triage surface

**PRs as a request surface: no.** _(Set to `yes` if this repo treats external pull requests as feature requests; `/triage` reads this flag.)_

When set to `yes`, PRs run through the same labels and states as issues, using the `gh pr` equivalents:

- **Read a PR**: `gh pr view <number> --comments` and `gh pr diff <number>` for the diff.
- **List external PRs for triage**: `gh pr list --json number,title,author,authorAssociation`, then keep only PRs whose `authorAssociation` is not `OWNER`, `MEMBER` or `COLLABORATOR` (a contributor's PR, not a maintainer's in-flight work).
- **Comment / label / close**: `gh pr comment`, `gh pr edit --add-label`/`--remove-label`, `gh pr close`.

GitHub numbers issues and PRs from one shared sequence, so `#42` names exactly one issue or PR.

## When a skill says "publish to the issue tracker"

Create a GitHub issue.

## When a skill says "fetch the relevant ticket"

Run `gh issue view <number> --comments`.

## Wayfinding operations

Used by `/wayfinder`. The **map** is a single issue with **child** issues as tickets.

- **Map**: a single issue labelled `wayfinder:map`, holding the Notes / Decisions-so-far / Fog body. `gh issue create --label wayfinder:map`.
- **Child ticket**: an issue carrying `Part of #<map>` at the top of its body and labels `wayfinder:<type>` (`research`/`prototype`/`grilling`/`task`), attached to the map as a GitHub **sub-issue**: `gh api -X POST repos/drkr-io/sorana/issues/<map>/sub_issues -F sub_issue_id=<child-id>`, where `<child-id>` is the issue's database id (`gh api repos/drkr-io/sorana/issues/<child> --jq .id`), not its number. Once claimed, the ticket is assigned to the driving dev.
- **Blocking**: GitHub's native **issue dependency** ("Blocked by"), the canonical, UI-visible representation. Add it with `gh api -X POST repos/drkr-io/sorana/issues/<child>/dependencies/blocked_by -F issue_id=<blocker-id>` (`<blocker-id>` is the blocker's database id, as above). Where dependencies are unavailable, fall back to a `Blocked by: #<n>, #<n>` line at the top of the body. A ticket is unblocked when every blocker is closed.
- **Frontier query**: list the map's children with `gh api repos/drkr-io/sorana/issues/<map>/sub_issues`, keep the open ones, and drop any with an open blocker (an open issue in `gh api repos/drkr-io/sorana/issues/<child>/dependencies/blocked_by`, or in the `Blocked by` line) or an assignee; first in map order wins.
- **Claim**: `gh issue edit <n> --add-assignee @me`, the session's first write.
- **Resolve**: `gh issue close <n> --comment "<answer>"`, then append a context pointer (gist + link) to the map's Decisions-so-far.
