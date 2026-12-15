package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSharedWorktreeRegistration(t *testing.T) {
	fixture(t, "")
	run, err := dispatchTestRun(t, "--local")
	must(t, err)
	ctx := t.Context()
	linked, err := run.target("").newTree(ctx, "linked", run.Base)
	must(t, err)
	other := &Run{Repository: Repository{Dir: linked}, dir: t.TempDir()}
	file, err := os.Open(gitOutput(t, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	must(t, err)
	defer file.Close()
	must(t, syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	short, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	if _, err = other.target("").newTree(short, "cancelled", run.Base); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("concurrent add did not wait", err)
	}
	left, err := os.ReadDir(other.path("trees"))
	must(t, err)
	if len(left) != 0 {
		t.Fatal("cancelled registration left a checkout")
	}
	must(t, syscall.Flock(int(file.Fd()), syscall.LOCK_UN))
	failures := make(chan error, 8)
	for i := range 8 {
		go func() {
			owner := run
			if i%2 == 1 {
				owner = other
			}
			dir, err := owner.target("").newTree(ctx, fmt.Sprintf("role-%d", i), run.Base)
			if err == nil {
				if _, err = os.Stat(filepath.Join(dir, "README")); err == nil {
					err = owner.target("").gitWorktree(ctx, "remove", dir)
				}
			}
			failures <- err
		}()
	}
	for range 8 {
		must(t, <-failures)
	}
	must(t, run.target("").gitWorktree(ctx, "remove", linked))
	if strings.Count(gitOutput(t, "worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("unexpected linked checkout")
	}
}
