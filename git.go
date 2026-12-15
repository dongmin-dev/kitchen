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
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("%s %s: %w: %.700s", args[0], args[1], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(out.String()), nil
}
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return runCommand(ctx, dir, append([]string{"git"}, args...)...)
}
func originID(ctx context.Context, repo string) (string, error) {
	url, err := git(ctx, repo, "remote", "get-url", "--push", "--all", "origin")
	if err != nil {
		return "", err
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
	raw, err := git(ctx, repo, args...)
	if err != nil {
		return refs, err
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
	refs, err := remoteHeads(ctx, repo, "")
	if err != nil {
		return "", "", err
	}
	verify := func() (string, error) { return git(ctx, repo, "rev-parse", "--verify", refs.base+"^{commit}") }
	sha, err := verify()
	if err != nil {
		if _, err = git(ctx, repo, "fetch", "--no-tags", "origin", "refs/heads/"+refs.branch); err != nil {
			return "", "", err
		}
		sha, err = verify()
	}
	return refs.branch, sha, err
}

// Git can enumerate a sibling while its commondir is only partially
// initialized.
func (target Target) gitWorktree(ctx context.Context, args ...string) error {
	common, err := git(ctx, target.Dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	file, err := os.Open(common)
	if err != nil {
		return err
	}
	lock, err := waitForFlock(ctx, file, 25*time.Millisecond)
	if err != nil {
		return err
	}
	defer lock.Close()
	_, err = git(ctx, target.Dir, append([]string{"worktree"}, args...)...)
	return err
}

func (target Target) newTree(ctx context.Context, label, sha string) (string, error) {
	parent := target.path("trees")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, label+"-")
	if err != nil {
		return "", err
	}
	group := dir
	if target.Name != "" {
		dir = filepath.Join(group, target.Name)
	}
	if err = target.gitWorktree(ctx, "add", "--detach", dir, sha); err != nil {
		if group != dir {
			defer os.Remove(group)
		}
		_ = os.Remove(dir)
		return "", err
	}
	return dir, nil
}
func requirePristine(ctx context.Context, dir, sha string) error {
	current, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	changes, err := git(ctx, dir, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return err
	}
	if current != sha || changes != "" {
		return errors.New("checkout or tracked files changed during verification")
	}
	return nil
}
func commitWork(ctx context.Context, dir, base, message string) (string, error) {
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if head != base {
		return "", errors.New("agent changed Git history, see " + dir)
	}
	if _, err = git(ctx, dir, "add", "-A", "--", "."); err != nil {
		return "", err
	}
	changes, err := git(ctx, dir, "diff", "--cached", "--name-only")
	if err != nil {
		return "", err
	}
	if changes == "" {
		return "", errors.New("no changes produced in " + dir)
	}
	if _, err = git(ctx, dir, "commit", "-m", message); err != nil {
		return "", err
	}
	head, err = git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return head, requirePristine(ctx, dir, head)
}

const conflictRole = "conflict"

func (target Target) firstWorkerProvider() Provider {
	for _, task := range target.Plan.Tasks {
		if task.Repo == target.Name {
			return task.Agent
		}
	}
	return target.Plan.Tasks[0].Agent
}

func (target Target) resolveConflicts(ctx context.Context, dir string, mergeErr error) error {
	files, err := git(ctx, dir, "diff", "--name-only", "--diff-filter=U")
	if err != nil || files == "" {
		return mergeErr
	}
	instructions := "Resolve ONLY the current merge conflicts, preserving both tasks. Do not commit. Files:\n" + files
	if _, err = target.implement(ctx, dir, conflictRole, target.firstWorkerProvider(), instructions, nil); err != nil {
		return err
	}
	for _, args := range [][]string{{"add", "-u"}, {"diff", "--cached", "--check"}, {"commit", "--no-edit"}} {
		if _, err = git(ctx, dir, args...); err != nil {
			return err
		}
	}
	return nil
}

func (target Target) savedIntegration(ctx context.Context, ref string, commits []string) (string, error) {
	saved, err := git(ctx, target.Dir, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil || saved == "" {
		return "", err
	}
	for _, sha := range commits {
		if _, err := git(ctx, target.Dir, "merge-base", "--is-ancestor", sha, saved); err != nil {
			return "", errors.New("saved integration changed")
		}
	}
	return saved, nil
}

func (target Target) mergeCommits(ctx context.Context, commits []string) (string, error) {
	if len(commits) == 0 {
		return target.Base, nil
	}
	if len(commits) == 1 {
		return commits[0], nil
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(toJSON([]any{target.Name, target.Base, commits}))))
	ref := "refs/kitchen/" + target.ID + "/integrations/" + key
	file, err := os.OpenFile(target.path("integration-"+key+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return "", err
	}
	lock, err := waitForFlock(ctx, file, 50*time.Millisecond)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if saved, err := target.savedIntegration(ctx, ref, commits); err != nil || saved != "" {
		return saved, err
	}
	dir, err := target.newTree(ctx, "integrate", target.Base)
	if err != nil {
		return "", err
	}
	for i, sha := range commits {
		_, mergeErr := git(ctx, dir, "merge", "--no-ff", "--no-edit", "-m", fmt.Sprintf("Integrate task %d", i+1), sha)
		if mergeErr == nil {
			continue
		}
		if err = target.resolveConflicts(ctx, dir, mergeErr); err != nil {
			return "", err
		}
	}
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	for _, sha := range commits {
		if _, err = git(ctx, dir, "merge-base", "--is-ancestor", sha, head); err != nil {
			return "", err
		}
	}
	if err := requirePristine(ctx, dir, head); err != nil {
		return "", err
	}
	if _, err := git(ctx, target.Dir, "update-ref", ref, head, ""); err != nil {
		return "", err
	}
	target.removeUnusedTree(ctx, dir)
	return head, nil
}

func (target Target) updateBase(ctx context.Context) (bool, error) {
	if target.Config.Local {
		return false, nil
	}
	id, err := originID(ctx, target.Dir)
	if err != nil {
		return false, err
	}
	if id != target.Origin {
		return false, errors.New("origin changed, publication stopped")
	}
	base, sha, err := remoteBase(ctx, target.Dir)
	if err != nil {
		return false, err
	}
	if base != target.BaseRef {
		return false, errors.New("default branch renamed")
	}
	if sha == target.Base {
		return false, nil
	}
	if target.BaseUpdates >= 2 {
		return false, errors.New("default branch keeps changing, start a fresh run")
	}
	if _, err = git(ctx, target.Dir, "merge-base", "--is-ancestor", target.Base, sha); err != nil {
		return false, errors.New("default branch history changed, start a fresh run")
	}
	if target.ReadOnly {
		target.Base = sha
		target.Candidate = sha
		return true, nil
	}
	if err = target.enterPhase(phaseUpdatingBase); err != nil {
		return false, err
	}
	dir, err := target.newTree(ctx, "refresh", target.Candidate)
	if err != nil {
		return false, err
	}
	if _, err = git(ctx, dir, "merge", "--no-ff", "--no-edit", "-m", "Include updated base", sha); err != nil {
		return false, fmt.Errorf("cannot merge updated base cleanly: %w", err)
	}
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return false, err
	}
	if err = requirePristine(ctx, dir, head); err != nil {
		return false, err
	}
	changes, err := git(ctx, dir, "diff", "--name-only", sha, head)
	if err != nil {
		return false, err
	}
	if changes == "" {
		return false, errors.New("no remaining diff against updated base")
	}
	target.Candidate = head
	target.Base = sha
	if err = target.checkpoint(ctx); err != nil {
		return false, err
	}
	target.removeUnusedTree(ctx, dir)
	return true, nil
}
func (target Target) publish(ctx context.Context, destination string) error {
	pending := false
	if !target.Config.Local {
		var err error
		if pending, err = target.needsPush(ctx); err != nil {
			return err
		}
	}
	ref := "refs/heads/" + target.resultBranch()
	current, err := git(ctx, target.Dir, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return err
	}
	if current == "" {
		if _, err = git(ctx, target.Dir, "branch", target.resultBranch(), target.Candidate); err != nil {
			return err
		}
	} else if current != target.Candidate {
		return errors.New("local result branch changed, refusing to overwrite")
	}
	if target.Config.Local {
		return nil
	}
	if pending {
		if _, err = git(ctx, target.Dir, "push", "origin", target.Candidate+":"+ref); err != nil {
			return err
		}
	}
	remote, err := git(ctx, target.Dir, "ls-remote", "origin", ref)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(remote, target.Candidate+"\t") {
		return errors.New("pushed revision differs from verified revision")
	}
	query := fmt.Sprintf(`map(select(.headRefOid == "%s" and (.isCrossRepository | not))) | .[0].url // empty`, target.Candidate)
	url, err := runCommand(ctx, target.Dir, "gh", "pr", "list", "--repo", destination, "--base", target.BaseRef, "--head", target.resultBranch(), "--state", "open", "--json", "url,headRefOid,isCrossRepository", "--jq", query)
	if err != nil {
		return err
	}
	if url == "" {
		var body strings.Builder
		fmt.Fprintf(&body, "## Changes\n\n%s\n\n## Verification\n\nCommit %s\n\n", target.Plan.Title, target.Candidate)
		for _, report := range target.Reports {
			if report.Repo != target.Name && report.Name != integrationCheck && report.Name != figmaReviewCheck {
				continue
			}
			fmt.Fprintf(&body, "- %s · %s\n", report.Name, report.Status)
		}
		path := target.path("pr.md")
		if target.Name != "" {
			path = target.path(target.checkRole("pr") + ".md")
		}
		if err = os.WriteFile(path, []byte(body.String()), 0600); err != nil {
			return err
		}
		url, err = runCommand(ctx, target.Dir, "gh", "pr", "create", "--repo", destination, "--head", target.resultBranch(), "--base", target.BaseRef, "--title", target.Plan.Title, "--body-file", path)
		if err != nil {
			return err
		}
	}
	if !strings.HasPrefix(url, "https://") {
		return errors.New("could not confirm PR URL")
	}
	target.PR = url
	return nil
}
func (target Target) pushRepository(ctx context.Context) (string, error) {
	repo, err := git(ctx, target.Dir, "remote", "get-url", "--push", "origin")
	if err != nil {
		return "", err
	}
	// Resolve the push target explicitly even when gh has a different default repo.
	name, err := runCommand(ctx, target.Dir, "gh", "repo", "view", repo, "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	if err == nil && !strings.Contains(name, "/") {
		return "", errors.New("unknown GitHub repository")
	}
	return name, err
}

func (run *Run) removeTrees(ctx context.Context, discard bool) error {
	entries, err := os.ReadDir(run.path("trees"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			errs = append(errs, run.removeTreeGroup(ctx, filepath.Join(run.path("trees"), entry.Name()), discard))
		}
	}
	return errors.Join(errs...)
}

func (run *Run) releaseResources(ctx context.Context, discard bool) error {
	unfinished := run.Phase != phaseDone
	if unfinished && !discard {
		return errors.New("use clean --discard ID to abandon an inactive run, including uncommitted work")
	}
	if err := run.closePanels(ctx, discard); err != nil {
		return err
	}
	if err := run.removeSimulator(ctx); err != nil {
		return err
	}
	if err := run.removeTrees(ctx, discard); err != nil {
		return err
	}
	if !run.Plan.designOnly() {
		for _, target := range run.targets() {
			target.dropPins(ctx)
		}
	}
	return run.enterPhase(phaseCleaned)
}

func (run *Run) cleanup(ctx context.Context, discard, purge bool) error {
	file, err := run.lock()
	if err != nil {
		return err
	}
	defer file.Close()
	run, err = loadRun(run.ID)
	if err != nil {
		return err
	}
	if run.Phase != phaseCleaned {
		if err = run.releaseResources(ctx, discard); err != nil {
			return err
		}
	}
	if err := run.retryDeletes(ctx); err != nil {
		if !purge {
			return fmt.Errorf("Codex cleanup pending. Retry kitchen clean %s: %w", run.ID, err)
		}
		fmt.Fprintln(os.Stderr, "Codex conversations left in place:", err)
	}
	if purge {
		return os.RemoveAll(run.dir)
	}
	return nil
}
