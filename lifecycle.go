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

func (j *Run) removeUnusedTree(ctx context.Context, dir string) {
	group := j.treeGroup(dir)
	if group == "" {
		return
	}
	for _, p := range openPanels(j) {
		if j.treeGroup(p.Dir) == group {
			return
		}
	}
	if e := j.removeTreeGroup(ctx, group, false); e != nil {
		fmt.Println("Retained checkout:", group, e)
	}
}

func (j *Run) closePanel(ctx context.Context, p *Panel, discard bool) error {
	j.layout.mutex.Lock()
	defer j.layout.mutex.Unlock()
	state, err := p.agentStatus(ctx)
	if err != nil {
		if !strings.Contains(err.Error(), "agent_not_found") {
			return err
		}
	} else {
		if state != "idle" && state != "done" && !(discard && state == "blocked") {
			return fmt.Errorf("panel %s is %s, leaving it open", p.PaneID, state)
		}
		if _, err = herdr(ctx, "pane", "close", p.PaneID); err != nil {
			return err
		}
	}
	if j.layout.splittablePane == p.PaneID {
		j.layout.splittablePane = ""
	}
	p.DeletePending = p.Provider == "codex" && codexRolePattern.MatchString(p.Role) && (err == nil || p.State == "finished")
	p.State = "closed"
	return saveJSON(p.path, p)
}

func (j *Run) retirePanel(ctx context.Context, p Panel) bool {
	if p.State != "finished" || p.PendingResult != "" {
		return false
	}
	if err := j.closePanel(ctx, &p, false); err != nil {
		fmt.Println("Retained pane:", err)
		return false
	}
	if err := j.deleteThread(ctx, p); err != nil {
		fmt.Printf("Codex cleanup pending for %s (kitchen clean %s): %v\n", p.AgentName, j.ID, err)
	}
	return true
}

func (j *Run) retireCheck(dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, p := range openPanels(j) {
		if p.Dir == dir && !j.retirePanel(ctx, p) {
			return
		}
	}
	j.removeUnusedTree(ctx, dir)
}

func (j *Run) trimWorkers(ctx context.Context, final bool) {
	ps := openPanels(j)
	left := min(2, j.Config.MaxParallel)
	for i := len(ps) - 1; i >= 0; i-- {
		p := ps[i]
		if p.State != "finished" {
			continue
		}
		if !final {
			if p.Role == "designer" {
				continue
			}
			if isWorker(p.Role) {
				if i, ok := j.workerIndex(p.Role); !ok || j.TaskCommits[i] == "" {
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
		if j.retirePanel(ctx, p) {
			j.removeUnusedTree(ctx, p.Dir)
		}
	}
}

func (j *Run) restoreLayout(ctx context.Context) {
	for _, p := range openPanels(j) {
		if p.Workspace != "" {
			if _, e := p.agentStatus(ctx); e == nil {
				j.layout.workspace = p.Workspace
				return
			}
		}
	}
}

func (j *Run) recoveryBranch() string { return "kitchen-recovery/" + j.ID }
func (j Target) checkpoint(ctx context.Context) error {
	if j.Candidate == "" {
		return errors.New("missing candidate")
	}
	ref := "refs/heads/" + j.recoveryBranch()
	current, e := git(ctx, j.Dir, "for-each-ref", "--format=%(objectname)", ref)
	if e != nil {
		return e
	}
	if current != j.Candidate {
		if current != j.Saved {
			return errors.New("recovery branch changed, refusing to overwrite")
		}
		if current != "" {
			if _, e = git(ctx, j.Dir, "merge-base", "--is-ancestor", current, j.Candidate); e != nil {
				return e
			}
			if used, err := git(ctx, j.Dir, "for-each-ref", "--format=%(worktreepath)", ref); err != nil || used != "" {
				return errors.New("recovery branch checked out, refusing to move it")
			}
		}
		if e = saveJSON(j.path("run.json"), j.Run); e != nil {
			return e
		}
		if _, e = git(ctx, j.Dir, "update-ref", ref, j.Candidate, current); e != nil {
			return e
		}
	}
	j.Saved = j.Candidate
	return saveJSON(j.path("run.json"), j.Run)
}

func (j *Run) pinTask(ctx context.Context, i int, sha string) error {
	_, e := git(ctx, j.target(j.Plan.Tasks[i].Repo).Dir, "update-ref", fmt.Sprintf("refs/kitchen/%s/task-%d", j.ID, i+1), sha)
	return e
}

func (j *Run) settlePendingHandoffs(ctx context.Context, retry bool) error {
	for _, p := range openPanels(j) {
		if p.PendingResult == "" {
			continue
		}
		s, err := p.agentStatus(ctx)
		if err != nil && !strings.Contains(err.Error(), "agent_not_found") {
			return err
		}
		if err == nil && s != "idle" && s != "done" {
			return fmt.Errorf("%s still %s, no replacement started", p.AgentName, s)
		}
		agentGone := err != nil
		editsOnlyItsCheckout := !j.Plan.designOnly()
		b, e := os.ReadFile(p.PendingResult)
		if e != nil {
			if !os.IsNotExist(e) {
				return e
			}
			if !retry && !(agentGone && editsOnlyItsCheckout) {
				return fmt.Errorf("%s has no handoff yet. Inspect before using resume --retry-missing", p.AgentName)
			}
		} else if p.BaseRevision != "" && isWorker(p.Role) {
			var r Report
			if decodeStrict(b, &r) == nil && r.Status == "PASS" && strings.TrimSpace(r.Detail) != "" {
				i, ok := j.workerIndex(p.Role)
				if !ok {
					return errors.New("invalid worker role")
				}
				r := j.target(j.Plan.Tasks[i].Repo)
				if !r.owns(p.Dir) {
					return errors.New("worker handoff repository changed")
				}
				if e := j.verifySiblings(ctx, filepath.Dir(p.Dir), r.Name, p.Siblings); e != nil {
					return e
				}
				if j.TaskCommits[i] == "" && r.Candidate == "" {
					sha, err := commitWork(ctx, p.Dir, p.BaseRevision, fmt.Sprintf("%s (task %d)", j.Plan.Title, i+1))
					if err != nil {
						return err
					}
					if err = j.pinTask(ctx, i, sha); err != nil {
						return err
					}
					j.TaskCommits[i] = sha
					if err = saveJSON(j.path("run.json"), j); err != nil {
						return err
					}
				} else if r.Candidate == p.BaseRevision {
					var sha string
					var err error
					if j.Phase == "confirming decisions" || p.Recheck {
						sha, err = commitRecheck(ctx, p.Dir, p.BaseRevision)
					} else {
						sha, err = commitWork(ctx, p.Dir, p.BaseRevision, "Fix verification findings")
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
		} else if p.Role == "designer" && j.designTarget().Candidate == "" {
			var d Design
			if err := decodeStrict(b, &d); err != nil {
				if j.Plan.designOnly() {
					return fmt.Errorf("invalid pending Figma handoff %s: %w", p.PendingResult, err)
				}
			} else if d.Status == "PASS" {
				previous, err := j.readDesign()
				if err != nil && !os.IsNotExist(err) {
					return err
				}
				if e = j.saveDesign(ctx, p.Dir, j.designTarget().Base, previous, d, p.Decisions); e != nil {
					return e
				}
			}
		}
		p.PendingResult = ""
		p.State = "finished"
		if e = saveJSON(p.path, p); e != nil {
			return e
		}
		if isCheck(p.Role) {
			j.retireCheck(p.Dir)
		}
	}
	return nil
}

func (j Target) dropPins(ctx context.Context) {
	refs, e := git(ctx, j.Dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/kitchen/"+j.ID+"/")
	if e == nil {
		for _, line := range strings.Split(refs, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				_, _ = git(ctx, j.Dir, "update-ref", "-d", fields[0], fields[1])
			}
		}
	}
	if j.Saved == "" || j.Phase != "publishing" {
		return
	}
	ref := "refs/heads/" + j.recoveryBranch()
	if used, err := git(ctx, j.Dir, "for-each-ref", "--format=%(worktreepath)", ref); err == nil && used == "" {
		_, _ = git(ctx, j.Dir, "update-ref", "-d", ref, j.Saved)
	}
}
