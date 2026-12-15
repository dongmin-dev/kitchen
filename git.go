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

func runCommand(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := newProcess(ctx, dir, args...)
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
	return runCommand(ctx, dir, append([]string{"git"}, a...)...)
}
func originID(ctx context.Context, repo string) (string, error) {
	url, e := git(ctx, repo, "remote", "get-url", "--push", "--all", "origin")
	if e != nil {
		return "", e
	}
	if url == "" || strings.ContainsAny(url, "\r\n") {
		return "", errors.New("origin must have exactly one push destination")
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(url))), nil
}

type RemoteRefs struct {
	branch, base, result string
}

func remoteHeads(ctx context.Context, repo, result string) (RemoteRefs, error) {
	var refs RemoteRefs
	args := []string{"ls-remote", "--symref", "origin", "HEAD"}
	if result != "" {
		args = append(args, result)
	}
	raw, e := git(ctx, repo, args...)
	if e != nil {
		return refs, e
	}
	for _, line := range strings.Split(raw, "\n") {
		value, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		switch ref {
		case "HEAD":
			if branch, ok := strings.CutPrefix(value, "ref: refs/heads/"); ok {
				refs.branch = branch
			} else {
				refs.base = value
			}
		case result:
			refs.result = value
		}
	}
	if refs.branch == "" || refs.base == "" {
		return refs, errors.New("origin needs a default branch with a commit")
	}
	return refs, nil
}

func remoteBase(ctx context.Context, repo string) (string, string, error) {
	refs, e := remoteHeads(ctx, repo, "")
	if e != nil {
		return "", "", e
	}
	verify := func() (string, error) { return git(ctx, repo, "rev-parse", "--verify", refs.base+"^{commit}") }
	sha, e := verify()
	if e != nil {
		if _, e = git(ctx, repo, "fetch", "--no-tags", "origin", "refs/heads/"+refs.branch); e != nil {
			return "", "", e
		}
		sha, e = verify()
	}
	return refs.branch, sha, e
}

// Git can enumerate a sibling while its commondir is only partially
// initialized.
func (j Target) gitWorktree(ctx context.Context, args ...string) error {
	common, err := git(ctx, j.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	f, err := os.Open(common)
	if err != nil {
		return err
	}
	lock, err := waitForFlock(ctx, f, 25*time.Millisecond)
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = git(ctx, j.Dir, append([]string{"worktree"}, args...)...)
	return err
}

func (j Target) newTree(ctx context.Context, label, sha string) (string, error) {
	parent := j.path("trees")
	if e := os.MkdirAll(parent, 0700); e != nil {
		return "", e
	}
	dir, e := os.MkdirTemp(parent, label+"-")
	if e != nil {
		return "", e
	}
	group := dir
	if j.Name != "" {
		dir = filepath.Join(group, j.Name)
	}
	if e = j.gitWorktree(ctx, "add", "--detach", dir, sha); e != nil {
		if group != dir {
			defer os.Remove(group)
		}
		_ = os.Remove(dir)
		return "", e
	}
	return dir, nil
}
func requirePristine(ctx context.Context, dir, sha string) error {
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
func commitWork(ctx context.Context, dir, base, msg string) (string, error) {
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
	return head, requirePristine(ctx, dir, head)
}
func (j Target) mergeCommits(ctx context.Context, commits []string) (string, error) {
	if len(commits) == 0 {
		return j.Base, nil
	}
	if len(commits) == 1 {
		return commits[0], nil
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(toJSON([]any{j.Name, j.Base, commits}))))
	ref := "refs/kitchen/" + j.ID + "/integrations/" + key
	file, e := os.OpenFile(j.path("integration-"+key+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return "", e
	}
	lock, e := waitForFlock(ctx, file, 50*time.Millisecond)
	if e != nil {
		return "", e
	}
	defer lock.Close()
	existing, e := git(ctx, j.Dir, "for-each-ref", "--format=%(objectname)", ref)
	if e != nil {
		return "", e
	}
	if existing != "" {
		for _, sha := range commits {
			if _, e := git(ctx, j.Dir, "merge-base", "--is-ancestor", sha, existing); e != nil {
				return "", errors.New("saved integration changed")
			}
		}
		return existing, nil
	}
	dir, e := j.newTree(ctx, "integrate", j.Base)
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
		provider := j.Plan.Tasks[0].Agent
		for _, task := range j.Plan.Tasks {
			if task.Repo == j.Name {
				provider = task.Agent
				break
			}
		}
		if _, e = j.implement(ctx, dir, "conflict", provider, "Resolve ONLY the current merge conflicts, preserving both tasks. Do not commit. Files:\n"+files, nil); e != nil {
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
	if err := requirePristine(ctx, dir, head); err != nil {
		return "", err
	}
	if _, err := git(ctx, j.Dir, "update-ref", ref, head, ""); err != nil {
		return "", err
	}
	j.removeUnusedTree(ctx, dir)
	return head, nil
}

func (j Target) updateBase(ctx context.Context) (bool, error) {
	if j.Config.Local {
		return false, nil
	}
	id, e := originID(ctx, j.Dir)
	if e != nil {
		return false, e
	}
	if id != j.Origin {
		return false, errors.New("origin changed, publication stopped")
	}
	base, sha, e := remoteBase(ctx, j.Dir)
	if e != nil {
		return false, e
	}
	if base != j.BaseRef {
		return false, errors.New("default branch renamed")
	}
	if sha == j.Base {
		return false, nil
	}
	if j.BaseUpdates >= 2 {
		return false, errors.New("default branch keeps changing, start a fresh run")
	}
	if _, e = git(ctx, j.Dir, "merge-base", "--is-ancestor", j.Base, sha); e != nil {
		return false, errors.New("default branch history changed, start a fresh run")
	}
	if j.ReadOnly {
		j.Base = sha
		j.Candidate = sha
		return true, nil
	}
	if e = j.enterPhase("updating base"); e != nil {
		return false, e
	}
	dir, e := j.newTree(ctx, "refresh", j.Candidate)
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
	if e = requirePristine(ctx, dir, head); e != nil {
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
	if e = j.checkpoint(ctx); e != nil {
		return false, e
	}
	j.removeUnusedTree(ctx, dir)
	return true, nil
}
func (j Target) publish(ctx context.Context, destination string) error {
	pending := false
	if !j.Config.Local {
		var e error
		if pending, e = j.needsPush(ctx); e != nil {
			return e
		}
	}
	ref := "refs/heads/" + j.resultBranch()
	current, e := git(ctx, j.Dir, "for-each-ref", "--format=%(objectname)", ref)
	if e != nil {
		return e
	}
	if current == "" {
		if _, e = git(ctx, j.Dir, "branch", j.resultBranch(), j.Candidate); e != nil {
			return e
		}
	} else if current != j.Candidate {
		return errors.New("local result branch changed, refusing to overwrite")
	}
	if j.Config.Local {
		return nil
	}
	if pending {
		if _, e = git(ctx, j.Dir, "push", "origin", j.Candidate+":"+ref); e != nil {
			return e
		}
	}
	remote, e := git(ctx, j.Dir, "ls-remote", "origin", ref)
	if e != nil {
		return e
	}
	if !strings.HasPrefix(remote, j.Candidate+"\t") {
		return errors.New("pushed revision differs from verified revision")
	}
	query := fmt.Sprintf(`map(select(.headRefOid == "%s" and (.isCrossRepository | not))) | .[0].url // empty`, j.Candidate)
	url, e := runCommand(ctx, j.Dir, "gh", "pr", "list", "--repo", destination, "--base", j.BaseRef, "--head", j.resultBranch(), "--state", "open", "--json", "url,headRefOid,isCrossRepository", "--jq", query)
	if e != nil {
		return e
	}
	if url == "" {
		var body strings.Builder
		fmt.Fprintf(&body, "## Changes\n\n%s\n\n## Verification\n\nCommit %s\n\n", j.Plan.Title, j.Candidate)
		for _, r := range j.Reports {
			if r.Repo != j.Name && r.Name != "integration" && r.Name != "figma-review" {
				continue
			}
			fmt.Fprintf(&body, "- %s · %s\n", r.Name, r.Status)
		}
		path := j.path("pr.md")
		if j.Name != "" {
			path = j.path(j.checkRole("pr") + ".md")
		}
		if e = os.WriteFile(path, []byte(body.String()), 0600); e != nil {
			return e
		}
		url, e = runCommand(ctx, j.Dir, "gh", "pr", "create", "--repo", destination, "--head", j.resultBranch(), "--base", j.BaseRef, "--title", j.Plan.Title, "--body-file", path)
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
func (j Target) pushRepository(ctx context.Context) (string, error) {
	repo, e := git(ctx, j.Dir, "remote", "get-url", "--push", "origin")
	if e != nil {
		return "", e
	}
	// Resolve the push target explicitly even when gh has a different default repo.
	name, e := runCommand(ctx, j.Dir, "gh", "repo", "view", repo, "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	if e == nil && !strings.Contains(name, "/") {
		return "", errors.New("unknown GitHub repository")
	}
	return name, e
}

func (j *Run) cleanup(ctx context.Context, discard, purge bool) error {
	f, e := j.lock()
	if e != nil {
		return e
	}
	defer f.Close()
	j, e = loadRun(j.ID)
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
			if e = j.removeTreeGroup(ctx, dir, discard); e != nil {
				errs = append(errs, e)
			}
		}
		if len(errs) > 0 {
			return errors.Join(errs...)
		}
		if !j.Plan.designOnly() {
			for _, r := range j.targets() {
				r.dropPins(ctx)
			}
		}
		if e = j.enterPhase("cleaned"); e != nil {
			return e
		}
	}
	if err := j.retryDeletes(ctx); err != nil {
		if !purge {
			return fmt.Errorf("Codex cleanup pending. Retry kitchen clean %s: %w", j.ID, err)
		}
		fmt.Fprintln(os.Stderr, "Codex conversations left in place:", err)
	}
	if purge {
		return os.RemoveAll(j.dir)
	}
	return nil
}
