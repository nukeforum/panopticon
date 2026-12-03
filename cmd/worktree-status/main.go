// Command worktree-status is the standalone form of `panopticon worktrees`:
// classify every git worktree and optionally clean up the finished ones.
package main

import (
	"os"

	"panopticon/internal/wtcli"
)

func main() {
	os.Exit(wtcli.Run("worktree-status", os.Args[1:], os.Stdout, os.Stderr))
}
