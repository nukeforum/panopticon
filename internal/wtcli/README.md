# internal/wtcli

The command line for worktree status and cleanup, shared by
`panopticon worktrees` and the standalone `worktree-status` binary
(`cmd/worktree-status`). What the states mean and how they are decided is in
[`internal/wtstatus`](../wtstatus/README.md).

```
panopticon worktrees [--repo PATH]... [--state STATE]... [--json] [--no-gh]
                     [--active-hours H] [--idle-days D]
panopticon worktrees --gc [--gc-states merged,dead,dangling] [--apply] [--progress]
```

| Flag | Meaning |
|---|---|
| `--repo PATH` | Repo to scan (repeatable). Default: cwd's repo plus every repo with a worktree under `$WORKTREE_ROOT` (default `~/projs/worktrees`). |
| `--state STATE` | Only show this state (repeatable). |
| `--json` | Machine-readable output. |
| `--no-gh` | Skip PR lookups. |
| `--active-hours H` | Activity this recent counts as `in-use` (default 2). |
| `--idle-days D` | A clean, pushed worktree with no PR idle this long is `dead` (default 14). |
| `--gc` | Print the plan to remove `merged`/`dead` worktrees and prune `dangling` registrations. |
| `--gc-states LIST` | States `--gc` acts on (default `merged,dead,dangling`). |
| `--apply` | With `--gc`: run the plan. |
| `--progress` | Print a line every 25 worktrees as the scan advances (`scanned 250 of 1200 worktrees of ~/src/app`). The scan runs git in every worktree and can take many minutes. |

`Run` (`wtcli.go`) is the entry point both commands call.
