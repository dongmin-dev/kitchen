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
	j, e := dispatchTestRun(t, "--local")
	must(t, e)
	ctx := t.Context()
	linked, e := j.target("").newTree(ctx, "linked", j.Base)
	must(t, e)
	other := &Run{Repository: Repository{Dir: linked}, dir: t.TempDir()}
	f, e := os.Open(gitOutput(t, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	must(t, e)
	defer f.Close()
	must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	short, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	if _, e = other.target("").newTree(short, "cancelled", j.Base); !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal("concurrent add did not wait", e)
	}
	left, e := os.ReadDir(other.path("trees"))
	must(t, e)
	if len(left) != 0 {
		t.Fatal("cancelled registration left a checkout")
	}
	must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_UN))
	failures := make(chan error, 8)
	for i := range 8 {
		go func() {
			owner := j
			if i%2 == 1 {
				owner = other
			}
			dir, err := owner.target("").newTree(ctx, fmt.Sprintf("role-%d", i), j.Base)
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
	must(t, j.target("").gitWorktree(ctx, "remove", linked))
	if strings.Count(gitOutput(t, "worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("unexpected linked checkout")
	}
}
