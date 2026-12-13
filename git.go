package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func command(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := process(ctx, dir, args...)
	var out, stderr strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if e := cmd.Run(); e != nil {
		if ctx.Err() != nil {
			e = ctx.Err()
		}
		return "", fmt.Errorf("%s %s: %w: %.700s", args[0], args[1], e, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(out.String()), nil
}
func git(ctx context.Context, dir string, a ...string) (string, error) {
	return command(ctx, dir, append([]string{"git"}, a...)...)
}
func originID(ctx context.Context, repo string) (string, error) {
	url, e := git(ctx, repo, "remote", "get-url", "--push", "origin")
	if e != nil {
		return "", e
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(url))), nil
}
func remoteBase(ctx context.Context, repo string) (string, string, error) {
	ref, e := git(ctx, repo, "ls-remote", "--symref", "origin", "HEAD")
	if e != nil {
		return "", "", e
	}
	fields := strings.Fields(ref)
	if len(fields) < 5 || fields[0] != "ref:" || !strings.HasPrefix(fields[1], "refs/heads/") {
		return "", "", errors.New("origin needs a default branch with a commit")
	}
	if _, e = git(ctx, repo, "fetch", "--no-tags", "origin", fields[1]); e != nil {
		return "", "", e
	}
	sha, e := git(ctx, repo, "rev-parse", "--verify", fields[3]+"^{commit}")
	return strings.TrimPrefix(fields[1], "refs/heads/"), sha, e
}

// Git can enumerate a sibling while its commondir is only partially
// initialized. Serialize registry edits on the shared directory inode,
// including controllers launched from different linked checkouts. The
// lock is released before any worker, build or check starts.
func (j *Job) worktree(ctx context.Context, args ...string) error {
	common, err := git(ctx, j.Repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	f, err := os.Open(common)
	if err != nil {
		return err
	}
	lock, err := takeLock(ctx, f, 25*time.Millisecond)
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = git(ctx, j.Repo, append([]string{"worktree"}, args...)...)
	return err
}

func (j *Job) tree(ctx context.Context, label, sha string) (string, error) {
	parent := j.path("trees")
	if e := os.MkdirAll(parent, 0700); e != nil {
		return "", e
	}
	dir, e := os.MkdirTemp(parent, label+"-")
	if e != nil {
		return "", e
	}
	if e = j.worktree(ctx, "add", "--detach", dir, sha); e != nil {
		_ = os.Remove(dir) // only an empty, unregistered placeholder
		return "", e
	}
	return dir, nil
}
func pristine(ctx context.Context, dir, sha string) error {
	current, e := git(ctx, dir, "rev-parse", "HEAD")
	if e != nil {
		return e
	}
	changes, e := git(ctx, dir, "status", "--porcelain", "--untracked-files=no")
	if e != nil {
		return e
	}
	if current != sha || changes != "" {
		return errors.New("checkout or tracked files changed during verification")
	}
	return nil
}
func record(ctx context.Context, dir, base, msg string) (string, error) {
	head, e := git(ctx, dir, "rev-parse", "HEAD")
	if e != nil {
		return "", e
	}
	if head != base {
		return "", errors.New("agent changed Git history, see " + dir)
	}
	if _, e = git(ctx, dir, "add", "-A", "--", "."); e != nil {
		return "", e
	}
	changes, e := git(ctx, dir, "diff", "--cached", "--name-only")
	if e != nil {
		return "", e
	}
	if changes == "" {
		return "", errors.New("no changes produced in " + dir)
	}
	if _, e = git(ctx, dir, "commit", "-m", msg); e != nil {
		return "", e
	}
	head, e = git(ctx, dir, "rev-parse", "HEAD")
	if e != nil {
		return "", e
	}
	return head, pristine(ctx, dir, head)
}
func (j *Job) combine(ctx context.Context, commits []string) (string, error) {
	if len(commits) == 0 {
		return j.Base, nil
	}
	if len(commits) == 1 {
		return commits[0], nil
	}
	dir, e := j.tree(ctx, "integrate", j.Base)
	if e != nil {
		return "", e
	}
	for i, sha := range commits {
		_, e = git(ctx, dir, "merge", "--no-ff", "--no-edit", "-m", fmt.Sprintf("Integrate task %d", i+1), sha)
		if e == nil {
			continue
		}
		files, err := git(ctx, dir, "diff", "--name-only", "--diff-filter=U")
		if err != nil || files == "" {
			return "", e
		}
		if _, e = j.implement(ctx, dir, "conflict", j.Plan.Tasks[0].Agent, "Resolve ONLY the current merge conflicts, preserving both tasks. Do not commit. Files:\n"+files); e != nil {
			return "", e
		}
		if _, e = git(ctx, dir, "add", "-u"); e != nil {
			return "", e
		}
		if _, e = git(ctx, dir, "diff", "--cached", "--check"); e != nil {
			return "", e
		}
		if _, e = git(ctx, dir, "commit", "--no-edit"); e != nil {
			return "", e
		}
	}
	head, e := git(ctx, dir, "rev-parse", "HEAD")
	if e != nil {
		return "", e
	}
	for _, sha := range commits {
		if _, e = git(ctx, dir, "merge-base", "--is-ancestor", sha, head); e != nil {
			return "", e
		}
	}
	if err := pristine(ctx, dir, head); err != nil {
		return "", err
	}
	if _, err := git(ctx, j.Repo, "update-ref", "refs/kitchen/"+j.ID+"/integrations/"+head, head); err != nil {
		return "", err
	}
	j.releaseTree(ctx, dir)
	return head, nil
}

// A busy repository can advance while workers are building. Include a clean
// fast-forward of the base in a new merge commit, then repeat all checks.
func (j *Job) refresh(ctx context.Context) (bool, error) {
	if j.Config.Local {
		return false, nil
	}
	id, e := originID(ctx, j.Repo)
	if e != nil {
		return false, e
	}
	if id != j.Origin {
		return false, errors.New("origin changed, publication stopped")
	}
	base, sha, e := remoteBase(ctx, j.Repo)
	if e != nil {
		return false, e
	}
	if base != j.BaseRef {
		return false, errors.New("default branch renamed")
	}
	if sha == j.Base {
		return false, nil
	}
	if j.Refreshes >= 2 {
		return false, errors.New("default branch keeps changing, start a fresh run")
	}
	if _, e = git(ctx, j.Repo, "merge-base", "--is-ancestor", j.Base, sha); e != nil {
		return false, errors.New("default branch history changed, start a fresh run")
	}
	if e = j.mark("updating base"); e != nil {
		return false, e
	}
	dir, e := j.tree(ctx, "refresh", j.Candidate)
	if e != nil {
		return false, e
	}
	if _, e = git(ctx, dir, "merge", "--no-ff", "--no-edit", "-m", "Include updated base", sha); e != nil {
		return false, fmt.Errorf("cannot merge updated base cleanly: %w", e)
	}
	head, e := git(ctx, dir, "rev-parse", "HEAD")
	if e != nil {
		return false, e
	}
	if e = pristine(ctx, dir, head); e != nil {
		return false, e
	}
	changes, e := git(ctx, dir, "diff", "--name-only", sha, head)
	if e != nil {
		return false, e
	}
	if changes == "" {
		return false, errors.New("no remaining diff against updated base")
	}
	j.Candidate = head
	j.Base = sha
	j.Refreshes++
	if e = j.checkpoint(ctx); e != nil {
		return false, e
	}
	j.releaseTree(ctx, dir)
	return true, nil
}
func (j *Job) publish(ctx context.Context) error {
	ref := "refs/heads/" + j.branch()
	current, e := git(ctx, j.Repo, "for-each-ref", "--format=%(objectname)", ref)
	if e != nil {
		return e
	}
	if current == "" {
		if _, e = git(ctx, j.Repo, "branch", j.branch(), j.Candidate); e != nil {
			return e
		}
	} else if current != j.Candidate {
		return errors.New("local result branch changed, refusing to overwrite")
	}
	if j.Config.Local {
		return nil
	}
	id, e := originID(ctx, j.Repo)
	if e != nil {
		return e
	}
	if id != j.Origin {
		return errors.New("origin changed, publication stopped")
	}
	base, sha, e := remoteBase(ctx, j.Repo)
	if e != nil {
		return e
	}
	if base != j.BaseRef || sha != j.Base {
		return errors.New("default branch advanced, start a fresh run against the new base")
	}
	// Push the verified SHA, not a potentially moved local branch. Never force-push.
	if _, e = git(ctx, j.Repo, "push", "origin", j.Candidate+":"+ref); e != nil {
		return e
	}
	remote, e := git(ctx, j.Repo, "ls-remote", "origin", ref)
	if e != nil {
		return e
	}
	if !strings.HasPrefix(remote, j.Candidate+"\t") {
		return errors.New("pushed revision differs from verified revision")
	}
	repo, e := git(ctx, j.Repo, "remote", "get-url", "--push", "origin")
	if e != nil {
		return e
	}
	// Resolve the push target explicitly even when gh has a different default repo.
	target, e := command(ctx, j.Repo, "gh", "repo", "view", repo, "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	if e != nil {
		return e
	}
	url, e := command(ctx, j.Repo, "gh", "pr", "list", "--repo", target, "--base", base, "--head", j.branch(), "--state", "open", "--json", "url", "--jq", ".[0].url // empty")
	if e != nil {
		return e
	}
	if url == "" {
		var body strings.Builder
		fmt.Fprintf(&body, "## Changes\n\n%s\n\n## Verification\n\nCommit %s\n\n", j.Plan.Title, j.Candidate)
		for _, r := range j.Reports {
			fmt.Fprintf(&body, "- %s · %s\n", r.Name, r.Status)
		}
		path := j.path("pr.md")
		if e = os.WriteFile(path, []byte(body.String()), 0600); e != nil {
			return e
		}
		url, e = command(ctx, j.Repo, "gh", "pr", "create", "--repo", target, "--head", j.branch(), "--base", base, "--title", j.Plan.Title, "--body-file", path)
		if e != nil {
			return e
		}
	}
	if !strings.HasPrefix(url, "https://") {
		return errors.New("could not confirm PR URL")
	}
	j.PR = url
	return nil
}
func (j *Job) clean(ctx context.Context) error { return j.cleanup(ctx, false, false) }
func (j *Job) cleanup(ctx context.Context, discard, purge bool) error {
	f, e := j.lock()
	if e != nil {
		return e
	}
	defer f.Close()
	j, e = load(j.ID)
	if e != nil {
		return e
	}
	if j.Phase != "cleaned" {
		interrupted := j.Phase != "done"
		if interrupted && !discard {
			return errors.New("use clean --discard ID to abandon an inactive run, including uncommitted work")
		}
		if e = j.closePanels(ctx, discard); e != nil {
			return e
		}
		if e = j.removeSimulator(ctx); e != nil {
			return e
		}
		entries, e := os.ReadDir(j.path("trees"))
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		var errs []error
		for _, d := range entries {
			if !d.IsDir() {
				continue
			}
			dir := filepath.Join(j.path("trees"), d.Name())
			args := []string{"remove"}
			if discard {
				args = append(args, "--force")
			}
			if e = j.worktree(ctx, append(args, dir)...); e != nil {
				if er := os.Remove(dir); er != nil && !os.IsNotExist(er) {
					errs = append(errs, e)
				}
			}
		}
		if len(errs) > 0 {
			return errors.Join(errs...)
		}
		j.dropPins(ctx)
		if e = j.mark("cleaned"); e != nil {
			return e
		}
	}
	if purge {
		if !validID.MatchString(j.ID) || j.dir != filepath.Join(root(), j.ID) {
			return errors.New("invalid run path")
		}
		return os.RemoveAll(j.dir)
	}
	return nil
}
