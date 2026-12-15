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

func (j *Job) releaseTree(ctx context.Context, dir string) {
	group := j.treeRoot(dir)
	if group == "" {
		return
	}
	for _, p := range panels(j) {
		if j.treeRoot(p.Dir) == group {
			return
		}
	}
	if e := j.removeGroup(ctx, group, false); e != nil {
		fmt.Println("Retained checkout:", group, e)
	}
}

// Persist closure before touching conversation history. Never hold the layout
// mutex while calling Codex, so independent checks can open and retire panes.
func (j *Job) closePanel(ctx context.Context, p *panel, discard bool) error {
	j.panes.mu.Lock()
	defer j.panes.mu.Unlock()
	state, err := p.observe(ctx)
	if err != nil {
		if !strings.Contains(err.Error(), "agent_not_found") {
			return err
		}
	} else {
		if state != "idle" && state != "done" && !(discard && state == "blocked") {
			return fmt.Errorf("panel %s is %s, leaving it open", p.Pane, state)
		}
		if _, err = herdr(ctx, "pane", "close", p.Pane); err != nil {
			return err
		}
	}
	if j.panes.half == p.Pane {
		j.panes.half = ""
	}
	p.DeletePending = p.Provider == "codex" && codexRole.MatchString(p.Role) && (err == nil || p.State == "finished")
	p.State = "closed"
	return save(p.path, p)
}

func (j *Job) retire(ctx context.Context, p panel) bool {
	if p.State != "finished" || p.Pending != "" {
		return false
	}
	if err := j.closePanel(ctx, &p, false); err != nil {
		fmt.Println("Retained pane:", err)
		return false
	}
	if err := j.deleteThread(ctx, p); err != nil {
		fmt.Printf("Codex cleanup pending for %s (kitchen clean %s): %v\n", p.Name, j.ID, err)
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

func (j *Job) recovery() string { return "kitchen-recovery/" + j.ID }
func (j target) checkpoint(ctx context.Context) error {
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
		if e = save(j.path("run.json"), j.Job); e != nil {
			return e
		}
		if _, e = git(ctx, j.Repo, "update-ref", ref, j.Candidate, current); e != nil {
			return e
		}
	}
	j.Saved = j.Candidate
	return save(j.path("run.json"), j.Job)
}

func (j *Job) pinTask(ctx context.Context, i int, sha string) error {
	_, e := git(ctx, j.target(j.Plan.Tasks[i].Repo).Repo, "update-ref", fmt.Sprintf("refs/kitchen/%s/task-%d", j.ID, i+1), sha)
	return e
}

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
			// A missing agent is not proof that its assignment was never run.
			if !retry {
				return fmt.Errorf("%s has no handoff yet. Inspect before using resume --retry-missing", p.Name)
			}
		} else if p.Revision != "" && strings.HasPrefix(p.Role, "worker-") {
			var r Report
			if decode(b, &r) == nil && r.Status == "PASS" && strings.TrimSpace(r.Detail) != "" {
				var n int
				if _, e = fmt.Sscanf(p.Role, "worker-%d", &n); e != nil || n < 1 || n > len(j.Tasks) {
					return errors.New("invalid worker role")
				}
				r := j.target(j.Plan.Tasks[n-1].Repo)
				if !r.owns(p.Dir) {
					return errors.New("worker handoff repository changed")
				}
				if e := j.verifyGroup(ctx, filepath.Dir(p.Dir), r.Name, p.Peers); e != nil {
					return e
				}
				if j.Tasks[n-1] == "" && r.Candidate == "" {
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
				} else if r.Candidate == p.Revision {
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
					r.Candidate = sha
					if err = r.checkpoint(ctx); err != nil {
						return err
					}
				}
			}
		} else if p.Role == "designer" && j.designer().Candidate == "" {
			var d design
			if err := decode(b, &d); err != nil {
				if j.Plan.designOnly() {
					return fmt.Errorf("invalid pending Figma handoff %s: %w", p.Pending, err)
				}
			} else if d.Status == "PASS" {
				previous, err := j.readDesign()
				if err != nil && !os.IsNotExist(err) {
					return err
				}
				if e = j.saveDesign(ctx, p.Dir, j.designer().Base, previous, d); e != nil {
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

func (j target) dropPins(ctx context.Context) {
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
