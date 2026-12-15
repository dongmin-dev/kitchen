package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

func (run *Run) owningTask(ctx context.Context, failure Report) int {
	best, score := -1, -1
	for i, task := range run.Plan.Tasks {
		if task.Repo != failure.Repo {
			continue
		}
		points := 0
		if task.NeedsDesign && (strings.HasPrefix(failure.Name, "ui-") || failure.Name == "figma-review") {
			points = 2
		}
		for _, path := range task.Paths {
			if len(path) > 1 && strings.Contains(failure.Detail, path) {
				points += 20 + min(len(path), 30)
			}
		}
		if sha := run.TaskCommits[i]; sha != "" {
			files, err := git(ctx, run.target(task.Repo).Dir, "diff", "--name-only", "-z", sha+"^", sha)
			if err == nil {
				paths := strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")
				matches := 0
				for _, path := range paths {
					if len(path) > 1 && strings.Contains(failure.Detail, path) {
						matches++
					}
				}
				if matches > 0 {
					points += 100*matches + 80/min(80, len(paths))
				}
			}
		}
		if points > score {
			best = i
			score = points
		}
	}
	return best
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
		next, err := commitWork(ctx, dir, target.Candidate, "Fix verification findings")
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
	type assignment struct {
		Target
		Check
	}
	var coreChecks, uiChecks []assignment
	for _, target := range run.targets() {
		if target.ReadOnly {
			continue
		}
		for _, check := range target.plannedChecks() {
			item := assignment{target, check}
			if strings.HasPrefix(check.name, "ui-") {
				uiChecks = append(uiChecks, item)
			} else {
				coreChecks = append(coreChecks, item)
			}
		}
	}
	var results []Report
	for i, group := range [][]assignment{coreChecks, uiChecks} {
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
