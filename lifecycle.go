package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Only clean a detached worktree registered to this job. Git refuses
// untracked or modified user files. Keep a failed checkout for inspection.
func (j *Job) releaseTree(ctx context.Context, dir string) {
	if filepath.Dir(dir) != j.path("trees") {
		return
	}
	if _, e := os.Lstat(filepath.Join(dir, ".git")); e != nil {
		return
	}
	if _, e := git(ctx, dir, "symbolic-ref", "-q", "HEAD"); e == nil {
		return
	}
	for _, p := range panels(j) {
		if p.Dir == dir {
			return
		}
	}
	if _, e := git(ctx, j.Repo, "worktree", "remove", dir); e != nil {
		fmt.Println("Retained checkout:", dir, e)
	}
}

func (j *Job) retire(ctx context.Context, p panel) bool {
	if p.State != "finished" {
		return false
	}
	j.panes.mu.Lock()
	defer j.panes.mu.Unlock()
	state, err := p.observe(ctx)
	if err != nil {
		if !strings.Contains(err.Error(), "agent_not_found") {
			return false
		}
	} else {
		if state != "idle" && state != "done" {
			return false
		}
		if _, err = herdr(ctx, "pane", "close", p.Pane); err != nil {
			fmt.Println("Retained pane:", err)
			return false
		}
	}
	if j.panes.half == p.Pane {
		j.panes.half = ""
	}
	p.State = "closed"
	if e := save(p.path, p); e != nil {
		fmt.Println(e)
		return false
	}
	return true
}

func (j *Job) releaseCheck(dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, p := range panels(j) {
		if p.Dir == dir && !j.retire(ctx, p) {
			return
		}
	}
	j.releaseTree(ctx, dir)
}

// Keep up to two implementation sessions warm plus the designer during
// verification. Committed results stay reachable even after retiring a pane.
func (j *Job) trimWorkers(ctx context.Context, final bool) {
	ps := panels(j)
	left := min(2, j.Config.Jobs)
	for i := len(ps) - 1; i >= 0; i-- {
		p := ps[i]
		if p.State != "finished" {
			continue
		}
		if !final {
			if p.Role == "designer" {
				continue
			}
			if strings.HasPrefix(p.Role, "worker-") {
				var n int
				if _, err := fmt.Sscanf(p.Role, "worker-%d", &n); err != nil || n < 1 || n > len(j.Tasks) || j.Tasks[n-1] == "" {
					continue
				}
				if left > 0 {
					left--
					continue
				}
			} else {
				continue
			}
		}
		if j.retire(ctx, p) {
			j.releaseTree(ctx, p.Dir)
		}
	}
}

func (j *Job) restoreLayout(ctx context.Context) {
	for _, p := range panels(j) {
		if p.Workspace != "" {
			if _, e := p.observe(ctx); e == nil {
				j.panes.workspace = p.Workspace
				return
			}
		}
	}
}

// The verified result branch is separate from this local recovery branch.
// Only advance from a checkpoint this controller previously wrote.
func (j *Job) recovery() string { return "kitchen-recovery/" + j.ID }
func (j *Job) checkpoint(ctx context.Context) error {
	if j.Candidate == "" {
		return errors.New("missing candidate")
	}
	ref := "refs/heads/" + j.recovery()
	current, e := git(ctx, j.Repo, "for-each-ref", "--format=%(objectname)", ref)
	if e != nil {
		return e
	}
	if current != j.Candidate {
		if current != j.Saved {
			return errors.New("recovery branch changed, refusing to overwrite")
		}
		if current != "" {
			if _, e = git(ctx, j.Repo, "merge-base", "--is-ancestor", current, j.Candidate); e != nil {
				return e
			}
			if used, err := git(ctx, j.Repo, "for-each-ref", "--format=%(worktreepath)", ref); err != nil || used != "" {
				return errors.New("recovery branch checked out, refusing to move it")
			}
		}
		if e = save(j.path("run.json"), j); e != nil {
			return e
		}
		if _, e = git(ctx, j.Repo, "update-ref", ref, j.Candidate, current); e != nil {
			return e
		}
	}
	j.Saved = j.Candidate
	return save(j.path("run.json"), j)
}

func (j *Job) pinTask(ctx context.Context, i int, sha string) error {
	_, e := git(ctx, j.Repo, "update-ref", fmt.Sprintf("refs/kitchen/%s/task-%d", j.ID, i+1), sha)
	return e
}

// Reject a second assignment while a live agent may still be working on
// the first. Adopt a late implementation handoff after a controller restart.
func (j *Job) reconcile(ctx context.Context, retry bool) error {
	for _, p := range panels(j) {
		if p.Pending == "" {
			continue
		}
		s, err := p.observe(ctx)
		if err != nil && !strings.Contains(err.Error(), "agent_not_found") {
			return err
		}
		if err == nil && s != "idle" && s != "done" {
			return fmt.Errorf("%s still %s, no replacement started", p.Name, s)
		}
		b, e := os.ReadFile(p.Pending)
		if e != nil {
			if !os.IsNotExist(e) {
				return e
			}
			if !retry && err == nil {
				return fmt.Errorf("%s has no handoff yet. Inspect before using resume --retry-missing", p.Name)
			}
		} else if p.Revision != "" && strings.HasPrefix(p.Role, "worker-") {
			var r Report
			if decode(b, &r) == nil && r.Status == "PASS" && strings.TrimSpace(r.Detail) != "" {
				var n int
				if _, e = fmt.Sscanf(p.Role, "worker-%d", &n); e != nil || n < 1 || n > len(j.Tasks) {
					return errors.New("invalid worker role")
				}
				if j.Tasks[n-1] == "" && j.Candidate == "" {
					sha, err := record(ctx, p.Dir, p.Revision, fmt.Sprintf("%s (task %d)", j.Plan.Title, n))
					if err != nil {
						return err
					}
					if err = j.pinTask(ctx, n-1, sha); err != nil {
						return err
					}
					j.Tasks[n-1] = sha
					if err = save(j.path("run.json"), j); err != nil {
						return err
					}
				} else if j.Candidate == p.Revision {
					// A late recheck can legitimately have no diff. Receipts
					// are still pending, so syncDecisions will reconfirm it.
					var sha string
					var err error
					if j.Phase == "confirming decisions" || p.Recheck {
						sha, err = recordRecheck(ctx, p.Dir, p.Revision)
					} else {
						sha, err = record(ctx, p.Dir, p.Revision, "Fix verification findings")
					}
					if err != nil {
						return err
					}
					j.Candidate = sha
					if err = j.checkpoint(ctx); err != nil {
						return err
					}
				}
			}
		} else if p.Role == "designer" && j.Candidate == "" {
			var d design
			if decode(b, &d) == nil && d.Status == "PASS" {
				if e = pristine(ctx, p.Dir, j.Base); e != nil {
					return e
				}
				if e = d.validate(); e != nil {
					return e
				}
				d.Acknowledged = nil
				if e = save(j.path("figma.json"), d); e != nil {
					return e
				}
			}
		}
		p.Pending = ""
		p.State = "finished"
		if e = save(p.path, p); e != nil {
			return e
		}
		if strings.HasPrefix(p.Role, "r") {
			j.releaseCheck(p.Dir)
		}
	}
	return nil
}

// Drop temporary refs only after publication or explicit clean. Preserve the
// recovery branch on discard, and any branch checked out or edited by a user.
func (j *Job) dropPins(ctx context.Context) {
	if !validID.MatchString(j.ID) {
		return
	}
	refs, e := git(ctx, j.Repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/kitchen/"+j.ID+"/")
	if e == nil {
		for _, line := range strings.Split(refs, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				_, _ = git(ctx, j.Repo, "update-ref", "-d", fields[0], fields[1])
			}
		}
	}
	if j.Saved == "" || j.Phase != "publishing" {
		return
	}
	ref := "refs/heads/" + j.recovery()
	if used, err := git(ctx, j.Repo, "for-each-ref", "--format=%(worktreepath)", ref); err == nil && used == "" {
		_, _ = git(ctx, j.Repo, "update-ref", "-d", ref, j.Saved)
	}
}
