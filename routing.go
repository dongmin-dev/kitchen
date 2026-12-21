package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	designTaskOnUIFailure = 2
	plannedPathMentioned  = 20
	longestPathCredit     = 30
	changedFileMentioned  = 100
	focusedCommitTieBreak = 80
)

func mentions(detail, path string) bool {
	return len(path) > 1 && strings.Contains(detail, path)
}

func (run *Run) changedFilesScore(ctx context.Context, task Task, sha, detail string) int {
	files, err := git(ctx, run.target(task.Repo).Dir, "diff", "--name-only", "-z", sha+"^", sha)
	if err != nil {
		return 0
	}
	changed := strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")
	mentioned := 0
	for _, path := range changed {
		if mentions(detail, path) {
			mentioned++
		}
	}
	if mentioned == 0 {
		return 0
	}
	return changedFileMentioned*mentioned + focusedCommitTieBreak/min(focusedCommitTieBreak, len(changed))
}

func (run *Run) ownershipScore(ctx context.Context, index int, failure Report) int {
	task := run.Plan.Tasks[index]
	score := 0
	if task.NeedsDesign && (isUICheck(failure.Name) || failure.Name == figmaReviewCheck) {
		score = designTaskOnUIFailure
	}
	for _, path := range task.Paths {
		if mentions(failure.Detail, path) {
			score += plannedPathMentioned + min(len(path), longestPathCredit)
		}
	}
	if sha := run.TaskCommits[index]; sha != "" {
		score += run.changedFilesScore(ctx, task, sha, failure.Detail)
	}
	return score
}

func (run *Run) owningTask(ctx context.Context, failure Report) int {
	owner, best := -1, -1
	for index, task := range run.Plan.Tasks {
		if task.Repo != failure.Repo {
			continue
		}
		if failure.Name == proofName(index) {
			return index
		}
		if score := run.ownershipScore(ctx, index, failure); score > best {
			owner, best = index, score
		}
	}
	return owner
}

func (run *Run) repair(ctx context.Context, failures []Report) error {
	groups := make([][]Report, len(run.TaskCommits))
	for _, failure := range failures {
		owner := run.owningTask(ctx, failure)
		if owner < 0 {
			return fmt.Errorf("no assigned worker for %s", failure.label())
		}
		groups[owner] = append(groups[owner], failure)
	}
	run.Round++
	for owner, group := range groups {
		if len(group) == 0 {
			continue
		}
		role := workerRole(owner)
		target := run.target(run.Plan.Tasks[owner].Repo)
		dir, err := target.workerTree(ctx, role, target.Candidate)
		if err != nil {
			return err
		}
		ids, err := target.implementBesideSiblings(ctx, dir, role, run.Plan.Tasks[owner].Agent, "Correct the following verified problems without weakening tests. Check which issues remain after earlier fixes and add regression coverage.\n"+toJSON(group), run.candidateHeads())
		if err != nil {
			return err
		}
		next, err := commitWork(ctx, dir, target.Candidate, fixCommitMessage)
		if err != nil {
			return err
		}
		target.Candidate = next
		if err = target.checkpoint(ctx); err != nil {
			return err
		}
		if err = run.acknowledge(ctx, role, ids); err != nil {
			return err
		}
		run.trimWorkers(ctx, false)
	}
	return nil
}

func (target Target) checkRole(name string) string {
	role := fmt.Sprintf("r%d-%s", target.Round, name)
	for i, repo := range target.Repositories {
		if repo.Name == target.Name {
			return fmt.Sprintf("%s-%d", role, i+1)
		}
	}
	return role
}

func (run *Run) runChecks(ctx context.Context) []Report {
	var results []Report
	for i, task := range run.Plan.Tasks {
		if !task.Proof.scripted() {
			continue
		}
		target := run.target(task.Repo)
		report := target.proofAt(ctx, i, integratedStage, target.Candidate, run.candidateHeads())
		results = append(results, report)
		if report.Status != verdictPass {
			return results
		}
	}
	type targetCheck struct {
		Target
		Check
	}
	var coreChecks, uiChecks []targetCheck
	for _, target := range run.targets() {
		if target.ReadOnly {
			continue
		}
		evidence, err := target.reviewProofPaths()
		if err != nil {
			return append(results, Report{Repo: target.Name, Name: "evidence", Status: verdictBlocked, Detail: err.Error()})
		}
		for _, check := range target.plannedChecks() {
			if check.reviews() {
				check.instructions += evidence
			}
			if check.walksUI() {
				uiChecks = append(uiChecks, targetCheck{target, check})
			} else {
				coreChecks = append(coreChecks, targetCheck{target, check})
			}
		}
	}
	for i, group := range [][]targetCheck{coreChecks, uiChecks} {
		batch := make([]Report, len(group))
		parallel(ctx, len(group), run.Config.MaxParallel, func(index int) { batch[index] = group[index].cachedCheck(ctx, group[index].Check) })
		results = append(results, batch...)
		for _, report := range batch {
			if report.Status != verdictPass {
				return results
			}
		}
		if i == 0 && len(run.Repositories) > 1 && ctx.Err() == nil {
			combined := run.checkIntegration(ctx)
			results = append(results, combined)
			if combined.Status != verdictPass {
				return results
			}
		}
	}
	if run.Plan.Design != "" && ctx.Err() == nil {
		results = append(results, run.designTarget().compareWithFigma(ctx, results))
	}
	return results
}

func validOwnedPath(path string) bool {
	return filepath.IsLocal(path) && path != "." && strings.TrimSpace(path) != ""
}
