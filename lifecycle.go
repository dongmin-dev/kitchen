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

func (run *Run) removeUnusedTree(ctx context.Context, dir string) {
	group := run.treeGroup(dir)
	if group == "" {
		return
	}
	for _, panel := range openPanels(run) {
		if run.treeGroup(panel.Dir) == group {
			return
		}
	}
	if err := run.removeTreeGroup(ctx, group, false); err != nil {
		fmt.Println("Retained checkout:", group, err)
	}
}

func (run *Run) closePanel(ctx context.Context, panel *Panel, discard bool) error {
	run.layout.mutex.Lock()
	defer run.layout.mutex.Unlock()
	state, err := panel.agentStatus(ctx)
	if err != nil {
		if !herdrFailed(err, herdrAgentNotFound) {
			return err
		}
	} else {
		if !state.awaitsInput() && !(discard && state == agentBlocked) {
			return fmt.Errorf("panel %s is %s, leaving it open", panel.PaneID, state)
		}
		if _, err = herdr(ctx, "pane", "close", panel.PaneID); err != nil {
			return err
		}
	}
	if run.layout.splittablePane == panel.PaneID {
		run.layout.splittablePane = ""
	}
	panel.DeletePending = panel.Provider == codex && codexRolePattern.MatchString(panel.Role) && (err == nil || panel.State == panelFinished)
	panel.State = panelClosed
	return saveJSON(panel.path, panel)
}

func (run *Run) retirePanel(ctx context.Context, panel Panel) bool {
	if panel.State != panelFinished || panel.PendingResult != "" {
		return false
	}
	if err := run.closePanel(ctx, &panel, false); err != nil {
		fmt.Println("Retained pane:", err)
		return false
	}
	if err := run.deleteThread(ctx, panel); err != nil {
		fmt.Printf("Codex cleanup pending for %s (kitchen clean %s): %v\n", panel.AgentName, run.ID, err)
	}
	return true
}

func (run *Run) retireCheck(dir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, panel := range openPanels(run) {
		if panel.Dir == dir && !run.retirePanel(ctx, panel) {
			return
		}
	}
	run.removeUnusedTree(ctx, dir)
}

func (run *Run) trimWorkers(ctx context.Context, final bool) {
	panels := openPanels(run)
	left := min(2, run.Config.MaxParallel)
	for i := len(panels) - 1; i >= 0; i-- {
		panel := panels[i]
		if panel.State != panelFinished {
			continue
		}
		if !final {
			if panel.Role == designerRole {
				continue
			}
			if isWorker(panel.Role) {
				if i, ok := run.workerIndex(panel.Role); !ok || run.TaskCommits[i] == "" {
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
		if run.retirePanel(ctx, panel) {
			run.removeUnusedTree(ctx, panel.Dir)
		}
	}
}

func (run *Run) restoreLayout(ctx context.Context) {
	for _, panel := range openPanels(run) {
		if panel.Workspace != "" {
			if _, err := panel.agentStatus(ctx); err == nil {
				run.layout.workspace = panel.Workspace
				return
			}
		}
	}
}

func (run *Run) recoveryBranch() string { return "kitchen-recovery/" + run.ID }
func (target Target) checkpoint(ctx context.Context) error {
	if target.Candidate == "" {
		return errors.New("missing candidate")
	}
	ref := "refs/heads/" + target.recoveryBranch()
	current, err := git(ctx, target.Dir, "for-each-ref", "--format=%(objectname)", ref)
	if err != nil {
		return err
	}
	if current != target.Candidate {
		if current != target.Saved {
			return errors.New("recovery branch changed, refusing to overwrite")
		}
		if current != "" {
			if _, err = git(ctx, target.Dir, "merge-base", "--is-ancestor", current, target.Candidate); err != nil {
				return err
			}
			if used, err := git(ctx, target.Dir, "for-each-ref", "--format=%(worktreepath)", ref); err != nil || used != "" {
				return errors.New("recovery branch checked out, refusing to move it")
			}
		}
		if err = saveJSON(target.path("run.json"), target.Run); err != nil {
			return err
		}
		if _, err = git(ctx, target.Dir, "update-ref", ref, target.Candidate, current); err != nil {
			return err
		}
	}
	target.Saved = target.Candidate
	return saveJSON(target.path("run.json"), target.Run)
}

func (run *Run) pinTask(ctx context.Context, i int, sha string) error {
	_, err := git(ctx, run.target(run.Plan.Tasks[i].Repo).Dir, "update-ref", fmt.Sprintf("refs/kitchen/%s/task-%d", run.ID, i+1), sha)
	return err
}

const fixCommitMessage = "Fix verification findings"

func (run *Run) taskCommitMessage(task int) string {
	return fmt.Sprintf("%s (task %d)", run.Plan.Title, task+1)
}

func (run *Run) settlePendingHandoffs(ctx context.Context, retryMissing bool) error {
	for _, panel := range openPanels(run) {
		if panel.PendingResult == "" {
			continue
		}
		if err := run.settlePendingHandoff(ctx, &panel, retryMissing); err != nil {
			return err
		}
	}
	return nil
}

func (run *Run) settlePendingHandoff(ctx context.Context, panel *Panel, retryMissing bool) error {
	status, err := panel.agentStatus(ctx)
	agentGone := herdrFailed(err, herdrAgentNotFound)
	if err != nil && !agentGone {
		return err
	}
	if !agentGone && !status.awaitsInput() {
		return fmt.Errorf("%s still %s, no replacement started", panel.AgentName, status)
	}
	handoff, err := os.ReadFile(panel.PendingResult)
	switch {
	case os.IsNotExist(err):
		editsOnlyItsCheckout := !run.Plan.designOnly()
		if retryMissing || (agentGone && editsOnlyItsCheckout) {
			err = nil
		} else {
			err = fmt.Errorf("%s has no handoff yet. Inspect before using resume --retry-missing", panel.AgentName)
		}
	case err != nil:
	case panel.BaseRevision != "" && isWorker(panel.Role):
		err = run.commitLateWork(ctx, *panel, handoff)
	case panel.Role == designerRole && run.designTarget().Candidate == "":
		err = run.saveLateDesign(ctx, *panel, handoff)
	}
	// Consume a late PASS that failed proof. Keep the edits for the next
	// worker turn instead of retrying the stale result on every resume.
	if err != nil && !errors.Is(err, errProofRejected) {
		return err
	}
	panel.PendingResult = ""
	panel.State = panelFinished
	if err = errors.Join(err, saveJSON(panel.path, panel)); err != nil {
		return err
	}
	if isCheck(panel.Role) {
		run.retireCheck(panel.Dir)
	}
	return nil
}

func (run *Run) commitLateWork(ctx context.Context, panel Panel, handoff []byte) error {
	var report Report
	if decodeStrict(handoff, &report) != nil || report.Status != verdictPass || strings.TrimSpace(report.Detail) == "" {
		return nil
	}
	task, ok := run.workerIndex(panel.Role)
	if !ok {
		return errors.New("invalid worker role")
	}
	target := run.target(run.Plan.Tasks[task].Repo)
	if !target.owns(panel.Dir) {
		return errors.New("worker handoff repository changed")
	}
	if err := run.verifySiblings(ctx, filepath.Dir(panel.Dir), target.Name, panel.Siblings); err != nil {
		return err
	}
	if run.TaskCommits[task] == "" && target.Candidate == "" {
		sha, err := target.commitTask(ctx, task, panel.Dir, panel.BaseRevision, panel.Siblings)
		if err != nil {
			return err
		}
		if err = run.pinTask(ctx, task, sha); err != nil {
			return err
		}
		run.TaskCommits[task] = sha
		return saveJSON(run.path("run.json"), run)
	}
	if target.Candidate != panel.BaseRevision {
		return nil
	}
	var sha string
	var err error
	if run.Phase == phaseConfirmingDecisions || panel.Recheck {
		sha, err = commitRecheck(ctx, panel.Dir, panel.BaseRevision)
	} else {
		sha, err = commitWork(ctx, panel.Dir, panel.BaseRevision, fixCommitMessage)
	}
	if err != nil {
		return err
	}
	target.Candidate = sha
	return target.checkpoint(ctx)
}

func (run *Run) saveLateDesign(ctx context.Context, panel Panel, handoff []byte) error {
	var design Design
	if err := decodeStrict(handoff, &design); err != nil {
		if run.Plan.designOnly() {
			return fmt.Errorf("invalid pending Figma handoff %s: %w", panel.PendingResult, err)
		}
		return nil
	}
	if design.Status != verdictPass {
		return nil
	}
	previous, err := run.readDesign()
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return run.saveDesign(ctx, panel.Dir, run.designTarget().Base, previous, design, panel.Decisions)
}

func (target Target) dropPins(ctx context.Context) {
	refs, err := git(ctx, target.Dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/kitchen/"+target.ID+"/")
	if err == nil {
		for _, line := range strings.Split(refs, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				_, _ = git(ctx, target.Dir, "update-ref", "-d", fields[0], fields[1])
			}
		}
	}
	if target.Saved == "" || target.Phase != phasePublishing {
		return
	}
	ref := "refs/heads/" + target.recoveryBranch()
	if used, err := git(ctx, target.Dir, "for-each-ref", "--format=%(worktreepath)", ref); err == nil && used == "" {
		_, _ = git(ctx, target.Dir, "update-ref", "-d", ref, target.Saved)
	}
}
