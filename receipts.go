package main

import (
	"context"
	"fmt"
	"slices"
	"time"
)

func (d decision) waiting() []string {
	var pending []string
	if d.Answer != "" {
		for _, role := range d.Shared {
			if _, ok := d.Acknowledged[role]; !ok {
				pending = append(pending, role)
			}
		}
	}
	return pending
}

func (j *Job) acknowledge(ctx context.Context, role string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return j.editDecisions(ctx, func(ds *[]decision) error {
		now := time.Now()
		for i := range *ds {
			d := &(*ds)[i]
			if !slices.Contains(ids, d.ID) {
				continue
			}
			if d.Acknowledged == nil {
				d.Acknowledged = make(map[string]time.Time)
			}
			if _, ok := d.Acknowledged[role]; !ok {
				d.Acknowledged[role] = now
			}
		}
		return nil
	})
}

func (j *Job) syncDecisions(ctx context.Context) error {
	for {
		ds, e := j.decisions()
		if e != nil {
			return e
		}
		waiting := map[string]bool{}
		for _, d := range ds {
			for _, role := range d.waiting() {
				waiting[role] = true
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if e = j.mark("confirming decisions"); e != nil {
			return e
		}
		if waiting["designer"] && j.Plan.Design != "" {
			if e = j.design(ctx, true); e != nil {
				return e
			}
			delete(waiting, "designer")
		}
		for i, t := range j.Plan.Tasks {
			role := workerName(i)
			if !waiting[role] {
				continue
			}
			if e = j.target(t.Repo).recheckWorker(ctx, role, t); e != nil {
				return e
			}
			delete(waiting, role)
			j.trimWorkers(ctx, false)
		}
		if len(waiting) > 0 {
			return fmt.Errorf("unknown decision recipients: %v", waiting)
		}
	}
}

func (j target) recheckWorker(ctx context.Context, role string, t Task) error {
	dir, e := j.taskTree(ctx, role, j.Candidate)
	if e != nil {
		return e
	}
	status, e := git(ctx, dir, "status", "--porcelain")
	if e != nil {
		return e
	}
	if status != "" {
		dir, e = j.tree(ctx, role, j.Candidate)
		if e != nil {
			return e
		}
	}
	assignment := "Recheck completed work on this integrated revision against the shared Chef decisions. Original scope: " + t.Task + ". Change only what those decisions require. A no-change PASS is valid with specific evidence of compliance."
	ids, e := j.work(ctx, dir, role, t.Agent, assignment, j.revisions())
	if e != nil {
		return e
	}
	next, e := recordRecheck(ctx, dir, j.Candidate)
	if e != nil {
		return e
	}
	if next != j.Candidate {
		j.Candidate = next
		if e = j.checkpoint(ctx); e != nil {
			return e
		}
	}
	return j.acknowledge(ctx, role, ids)
}

func recordRecheck(ctx context.Context, dir, base string) (string, error) {
	status, e := git(ctx, dir, "status", "--porcelain")
	if e != nil {
		return "", e
	}
	if status == "" {
		return base, pristine(ctx, dir, base)
	}
	return record(ctx, dir, base, "Apply shared Chef decisions")
}
