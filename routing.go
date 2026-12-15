package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

func (j *Run) owningTask(ctx context.Context, f Report) int {
	best, score := -1, -1
	for i, t := range j.Plan.Tasks {
		if t.Repo != f.Repo {
			continue
		}
		points := 0
		if t.NeedsDesign && (strings.HasPrefix(f.Name, "ui-") || f.Name == "figma-review") {
			points = 2
		}
		for _, path := range t.Paths {
			if len(path) > 1 && strings.Contains(f.Detail, path) {
				points += 20 + min(len(path), 30)
			}
		}
		if sha := j.TaskCommits[i]; sha != "" {
			files, e := git(ctx, j.target(t.Repo).Dir, "diff", "--name-only", "-z", sha+"^", sha)
			if e == nil {
				paths := strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")
				matches := 0
				for _, path := range paths {
					if len(path) > 1 && strings.Contains(f.Detail, path) {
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

func (j *Run) repair(ctx context.Context, failures []Report) error {
	groups := make([][]Report, len(j.TaskCommits))
	for _, f := range failures {
		owner := j.owningTask(ctx, f)
		if owner < 0 {
			return fmt.Errorf("no assigned worker for %s", f.label())
		}
		groups[owner] = append(groups[owner], f)
	}
	j.Round++
	for owner, group := range groups {
		if len(group) == 0 {
			continue
		}
		role := workerRole(owner)
		r := j.target(j.Plan.Tasks[owner].Repo)
		dir, e := r.workerTree(ctx, role, r.Candidate)
		if e != nil {
			return e
		}
		ids, e := r.implementBesideSiblings(ctx, dir, role, j.Plan.Tasks[owner].Agent, "Correct the following verified problems without weakening tests. Check which issues remain after earlier fixes and add regression coverage.\n"+toJSON(group), j.candidateHeads())
		if e != nil {
			return e
		}
		next, e := commitWork(ctx, dir, r.Candidate, "Fix verification findings")
		if e != nil {
			return e
		}
		r.Candidate = next
		if e = r.checkpoint(ctx); e != nil {
			return e
		}
		if e = j.acknowledge(ctx, role, ids); e != nil {
			return e
		}
		j.trimWorkers(ctx, false)
	}
	return nil
}

func (r Target) checkRole(name string) string {
	role := fmt.Sprintf("r%d-%s", r.Round, name)
	for i, repo := range r.Repositories {
		if repo.Name == r.Name {
			return fmt.Sprintf("%s-%d", role, i+1)
		}
	}
	return role
}

func (j *Run) runChecks(ctx context.Context) []Report {
	type assignment struct {
		Target
		Check
	}
	var core, ui []assignment
	for _, r := range j.targets() {
		if r.ReadOnly {
			continue
		}
		for _, c := range r.plannedChecks() {
			item := assignment{r, c}
			if strings.HasPrefix(c.name, "ui-") {
				ui = append(ui, item)
			} else {
				core = append(core, item)
			}
		}
	}
	var results []Report
	for i, group := range [][]assignment{core, ui} {
		batch := make([]Report, len(group))
		parallel(ctx, len(group), j.Config.MaxParallel, func(k int) { batch[k] = group[k].cachedCheck(ctx, group[k].Check) })
		results = append(results, batch...)
		for _, r := range batch {
			if r.Status != "PASS" {
				return results
			}
		}
		if i == 0 && len(j.Repositories) > 1 && ctx.Err() == nil {
			combined := j.checkIntegration(ctx)
			results = append(results, combined)
			if combined.Status != "PASS" {
				return results
			}
		}
	}
	if j.Plan.Design != "" && ctx.Err() == nil {
		results = append(results, j.designTarget().compareWithFigma(ctx, results))
	}
	return results
}

func validOwnedPath(path string) bool {
	return filepath.IsLocal(path) && path != "." && strings.TrimSpace(path) != ""
}
