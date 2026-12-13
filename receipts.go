package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

func sameIDs(expected, got []string) bool {
	if len(expected) != len(got) {
		return false
	}
	a, b := slices.Clone(expected), slices.Clone(got)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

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

// Record only IDs returned by this assignment. Answers published between
// its last read and commit must remain pending for the integration pass.
func (j *Job) acknowledge(ctx context.Context, role string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return j.editDecisions(ctx, func(ds *[]decision) error {
		now := time.Now()
		for _, id := range ids {
			idx := slices.IndexFunc(*ds, func(d decision) bool { return d.ID == id })
			if idx < 0 {
				return errors.New("unknown decision acknowledgment")
			}
			d := &(*ds)[idx]
			if d.Answer == "" || !slices.Contains(d.Shared, role) {
				return fmt.Errorf("%s is not a recipient of %s", role, id)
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

// Completed recipients may have released their pane before another worker
// asked. Recheck them in plan order on the integrated revision. Each edit
// must be durable before the next recipient sees it or verification starts.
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
			if e = j.design(ctx); e != nil {
				return e
			}
			delete(waiting, "designer")
		}
		for i, t := range j.Plan.Tasks {
			role := workerName(i)
			if !waiting[role] {
				continue
			}
			if e = j.recheckWorker(ctx, role, t); e != nil {
				return e
			}
			delete(waiting, role)
			j.trimWorkers(ctx, false)
		}
		if len(waiting) > 0 {
			return fmt.Errorf("unknown decision recipients: %v", waiting)
		}
		// A recheck can itself raise a question for an earlier role.
	}
}

func (j *Job) recheckWorker(ctx context.Context, role string, t Task) error {
	dir, e := j.taskTree(ctx, role, j.Candidate)
	if e != nil {
		return e
	}
	status, e := git(ctx, dir, "status", "--porcelain")
	if e != nil {
		return e
	}
	if status != "" {
		// A stopped turn may have left a draft. Preserve it separately.
		dir, e = j.tree(ctx, role, j.Candidate)
		if e != nil {
			return e
		}
	}
	assignment := "Recheck completed work on this integrated revision against the shared Chef decisions. Original scope: " + t.Task + ". Change only what those decisions require. A no-change PASS is valid with specific evidence of compliance."
	ids, e := j.implement(ctx, dir, role, t.Agent, assignment)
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
