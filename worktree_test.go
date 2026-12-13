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
	j, e := testJob(t, "--local")
	must(t, e)
	ctx := t.Context()
	linked, e := j.tree(ctx, "linked", j.Base)
	must(t, e)
	other := &Job{Repo: linked, dir: t.TempDir()}
	// Both jobs must see the same registry lock, even when launched
	// from separate checkouts. Canceling a wait leaves no placeholder.
	f, e := os.Open(g(t, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	must(t, e)
	defer f.Close()
	must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	short, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	if _, e = other.tree(short, "cancelled", j.Base); !errors.Is(e, context.DeadlineExceeded) {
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
			dir, err := owner.tree(ctx, fmt.Sprintf("role-%d", i), j.Base)
			if err == nil {
				if _, err = os.Stat(filepath.Join(dir, "README")); err == nil {
					err = owner.worktree(ctx, "remove", dir)
				}
			}
			failures <- err
		}()
	}
	for range 8 {
		must(t, <-failures)
	}
	must(t, j.worktree(ctx, "remove", linked))
	if strings.Count(g(t, "worktree", "list", "--porcelain"), "worktree ") != 1 {
		t.Fatal("unexpected linked checkout")
	}
}
