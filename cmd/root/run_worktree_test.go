package root

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/docker/docker-agent/pkg/cli"
	"github.com/docker/docker-agent/pkg/worktree"
)

// TestCleanupWorktreeAutoRemovesWhenClean verifies a pristine worktree is
// removed without prompting.
func TestCleanupWorktreeAutoRemovesWhenClean(t *testing.T) {
	t.Parallel()

	wt := createTestWorktree(t)

	var f runExecFlags
	f.cleanupWorktree(t.Context(), discardPrinter(), wt)

	assert.NoDirExists(t, wt.Dir)
}

// TestCleanupWorktreeKeepsDirtyWithoutConfirmation verifies that a worktree
// holding uncommitted work is preserved when the user does not confirm
// removal (here: stdin is at EOF, so the prompt reads no "yes").
func TestCleanupWorktreeKeepsDirtyWithoutConfirmation(t *testing.T) {
	wt := createTestWorktree(t)
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "untracked.txt"), []byte("x"), 0o644))

	setStdin(t, "") // EOF => prompt reads no answer => keep.

	var f runExecFlags
	f.cleanupWorktree(t.Context(), discardPrinter(), wt)

	assert.DirExists(t, wt.Dir)
}

// TestCleanupWorktreeRemovesDirtyOnConfirmation verifies that explicit
// confirmation discards a worktree that still holds work.
func TestCleanupWorktreeRemovesDirtyOnConfirmation(t *testing.T) {
	wt := createTestWorktree(t)
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "untracked.txt"), []byte("x"), 0o644))

	setStdin(t, "y\n")

	var f runExecFlags
	f.cleanupWorktree(t.Context(), discardPrinter(), wt)

	assert.NoDirExists(t, wt.Dir)
}

// TestCleanupWorktreeKeepsExistingPRBranch verifies that a pull request branch
// the user already had is neither deleted nor reported as deleted.
func TestCleanupWorktreeKeepsExistingPRBranch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script")
	}
	for _, state := range []string{"clean", "new commit", "commit on no branch"} {
		t.Run(state, func(t *testing.T) {
			repo := initTestRepo(t)
			git := func(dir string, args ...string) string {
				t.Helper()
				out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput()
				require.NoError(t, err, string(out))
				return strings.TrimSpace(string(out))
			}
			git(repo, "branch", "pr-test")
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\ngit fetch --quiet '"+repo+"' pr-test && git checkout pr-test\n"), 0o755))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			wt, err := worktree.CreatePR(t.Context(), repo, "123", worktree.WithRoot(t.TempDir()))
			require.NoError(t, err)
			if state == "commit on no branch" {
				git(wt.Dir, "checkout", "--detach")
			}
			if state != "clean" {
				git(wt.Dir, "commit", "--allow-empty", "-m", "agent work")
				setStdin(t, "y\n")
			}
			want := git(wt.Dir, "rev-parse", "pr-test")

			var out bytes.Buffer
			var f runExecFlags
			f.cleanupWorktree(t.Context(), cli.NewPrinter(&out), wt)

			assert.NoDirExists(t, wt.Dir)
			assert.Equal(t, want, git(repo, "rev-parse", "refs/heads/pr-test"))
			assert.Contains(t, out.String(), "Removed git worktree "+wt.Dir+". Kept branch pr-test, which existed before this run.")
			assert.NotContains(t, out.String(), "its branch, and all of this work")
			assert.Equal(t, state == "commit on no branch", strings.Contains(out.String(), "any uncommitted work and the commits that are on no branch"))
		})
	}
}

func discardPrinter() *cli.Printer {
	return cli.NewPrinter(io.Discard)
}

// setStdin replaces os.Stdin with a pipe pre-loaded with the given input for
// the duration of the test.
func setStdin(t *testing.T, input string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	if input != "" {
		_, err = w.WriteString(input)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })
}

func createTestWorktree(t *testing.T) *worktree.Worktree {
	t.Helper()
	dir := initTestRepo(t)

	wt, err := worktree.Create(t.Context(), dir, "", worktree.WithRoot(t.TempDir()))
	require.NoError(t, err)
	return wt
}
