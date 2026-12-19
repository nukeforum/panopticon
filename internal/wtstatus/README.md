# internal/wtstatus — worktree status

Puts every linked git worktree into exactly one state and plans the cleanup of
the finished ones. The same code runs as `panopticon worktrees`, as the
standalone `worktree-status` binary (`cmd/worktree-status`, for use from any
shell, e.g. behind a `worktree status` / `worktree gc` wrapper), and on
each SELF row's worktree line in the [`watch` dashboard](../tui/README.md#tracker-tab-pinned-self--accordion--two-level-cursor).
The command line (flags, report, `--gc`) is [`internal/wtcli`](../wtcli/README.md).

Repos scanned: cwd's repo plus every repo that owns a worktree directly under
`$WORKTREE_ROOT` (default `~/projs/worktrees`, `create-worktree`'s root), or
only the ones given with `--repo`. Claude Code's subagent worktrees
(`~/.claude/worktrees/<repo>/agent-*`) are included because git registers them
in the same repo. The primary worktree is never listed.

| state | means | `--gc` does |
|---|---|---|
| `dangling` | registered but its directory is gone/broken, or a directory under the root that no repo registered (orphan) | `git worktree prune` for the first kind; orphans are only reported |
| `in-use` | a process has its cwd inside, it is `git worktree lock`ed, or git / Claude Code activity within `--active-hours` (2) | nothing |
| `wip` | uncommitted files, or commits on no remote | nothing |
| `merged` | its PR merged and HEAD not past the merged head, or HEAD in the base branch (`origin/develop`, then `main`/`master`) | remove the worktree, `git branch -D` |
| `dead` | clean, every commit on a remote, and its PR closed unmerged, or no PR and idle `--idle-days` (14) | remove the worktree, `git branch -D` (recoverable from the remote) |
| `parked` | clean and pushed, with an open PR or recent activity | nothing |

The first matching row wins, in that order, and the order is the safety
argument: any sign of life or of unsaved work is caught before `merged` or
`dead` is considered. A branch with no commits beyond base yet is `parked`, not
`merged`, until it has been idle `--idle-days`.

## Signals

Nothing is stored; every run derives each state from signals that can't go
stale:

- *Process cwd*: one `lsof -d cwd` read. This catches shells, `claude`, Gradle
  daemons, and emulators started from the worktree.
- *Last activity*: the newest of the worktree's git admin files (`index`,
  `HEAD`, `logs/HEAD` under `<repo>/.git/worktrees/<name>/`), the newest Claude
  Code transcript for a session rooted there
  (`~/.claude/projects/<path with / and . as ->/*.jsonl`), and for an
  `agent-<id>` worktree its subagent transcript
  (`~/.claude/projects/*/*/subagents/agent-<id>.jsonl`). A subagent never
  changes its process's cwd, so that transcript is the only sign it is still
  working. Every git call runs with `--no-optional-locks` so the scan's own
  `git status` never rewrites the index and resets this clock.
- *Merged*: `gh pr list` lookups by head branch (any author), and
  `merge-base --is-ancestor`. The PR is what makes squash merges work: after a
  squash merge and remote-branch deletion the local commits are on no remote,
  but they are exactly what the PR merged. A commit past the merged head is
  `wip`.

## Cleanup

`--gc` prints the plan; `--gc --apply` runs it. Just before each removal it
re-checks the signals that change in minutes (process cwd, read at most every
30s, and activity), since the scan can be minutes old by then, and skips the
worktree if either shows life. `git worktree remove` itself refuses a worktree
with uncommitted changes, and a failed removal skips that worktree's branch
deletion.

One failure is finished instead of reported. `git worktree remove` checks the
worktree, drops it as a worktree, and only then deletes its files; on a large
worktree that last part can fail ("Directory not empty"), and git can then no
longer be asked to remove it. The clean-up deletes the rest of the folder
itself (the log says `finished after git stopped partway`) and goes on to the
branch. Before deleting, it names the files written since git started
(`written during the removal: …`, the first five and a count of the rest), or
says `nothing was written during the removal`: a file something else wrote
meanwhile is one way a directory is left not empty, and its name points at
the writer. It then names the directory git stopped at and what that still
holds (`git stopped at build/x, which holds …`, each entry with its
permissions and `new` if written since git started), found as the deepest
directory changed since git started, and any directory it could not read.
When no directory below the top was changed, it says `git stopped at the top
folder`, with how long git had been deleting, a count of the folders and
files left there, and the entry the folder lists first (git deletes in listing
order, so that is where it stopped). It does this only for a folder that was a checkout when the removal
began, has lost its `.git`, and is no longer in `git worktree list`; a
removal git refused is never finished behind its back. If the rest cannot be
deleted, the step counts as failed and the branch stays.

`Applier.Trace` is a diagnostic for those abandoned removals. It makes git's
checks (clean, not locked, no submodule), deletes the folder here the way git
does while recording any directory whose listing ended with entries still in
it (`traced removal: …`), and then runs `git worktree remove`, which drops a
worktree whose folder is already gone. A worktree that fails a check is not
traced.

A full scan of a repo the size of android with ~500 worktrees takes
several minutes, most of it `git status` in each worktree.

## Files

```
classify.go   State, Facts, Thresholds, Classify — the pure state machine
gather.go     Scanner: git porcelain, lsof cwds, transcript mtimes, gh PR lookups, repo discovery, orphans
gc.go         Plan / Apply cleanup steps, with the live re-check before each removal
```
