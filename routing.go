package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

func (j *Job) fixOwner(ctx context.Context, f Report) int {
	best, score := 0, 0
	for i, t := range j.Plan.Tasks {
		points := 0
		if t.NeedsDesign && (strings.HasPrefix(f.Name, "ui-") || f.Name == "figma-review") {
			points = 2
		}
		for _, path := range t.Paths {
			if len(path) > 1 && strings.Contains(f.Detail, path) {
				points += 20 + min(len(path), 30)
			}
		}
		if sha := j.Tasks[i]; sha != "" {
			files, e := git(ctx, j.Repo, "diff", "--name-only", "-z", sha+"^", sha)
			if e == nil {
				paths := strings.Split(strings.TrimSuffix(files, "\x00"), "\x00")
				// Restoring a previous tree or scaffolding an entire repository should
				// not take precedence over the worker who changed the specific module.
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

func (j *Job) repair(ctx context.Context, failures []Report) error {
	groups := make([][]Report, len(j.Tasks))
	for _, f := range failures {
		owner := j.fixOwner(ctx, f)
		groups[owner] = append(groups[owner], f)
	}
	j.Round++
	for owner, group := range groups {
		if len(group) == 0 {
			continue
		}
		role := fmt.Sprintf("worker-%d", owner+1)
		dir, e := j.taskTree(ctx, role, j.Candidate)
		if e != nil {
			return e
		}
		ids, e := j.implement(ctx, dir, role, j.Plan.Tasks[owner].Agent, "Correct the following verified problems without weakening tests. Check which issues remain after earlier fixes and add regression coverage.\n"+stringify(group))
		if e != nil {
			return e
		}
		next, e := record(ctx, dir, j.Candidate, "Fix verification findings")
		if e != nil {
			return e
		}
		j.Candidate = next
		if e = j.checkpoint(ctx); e != nil {
			return e
		}
		if e = j.acknowledge(ctx, role, ids); e != nil {
			return e
		}
		j.trimWorkers(ctx, false)
	}
	return nil
}

// Screens are always required on the final publishable revision. A failing
// review or automated check cannot justify another simulator or Figma run.
func (j *Job) inspect(ctx context.Context) []Report {
	var core, ui []check
	for _, c := range j.checks() {
		if strings.HasPrefix(c.name, "ui-") {
			ui = append(ui, c)
		} else {
			core = append(core, c)
		}
	}
	results := make([]Report, 0, len(core)+len(ui)+1)
	for _, group := range [][]check{core, ui} {
		batch := make([]Report, len(group))
		parallel(ctx, len(group), j.Config.Jobs, func(i int) { batch[i] = j.checked(ctx, group[i]) })
		results = append(results, batch...)
		for _, r := range batch {
			if r.Status != "PASS" {
				return results
			}
		}
	}
	if j.Plan.Design != "" && ctx.Err() == nil {
		results = append(results, j.compare(ctx, results))
	}
	return results
}

func validOwnedPath(path string) bool {
	return filepath.IsLocal(path) && path != "." && strings.TrimSpace(path) != ""
}
