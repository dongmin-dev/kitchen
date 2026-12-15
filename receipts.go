package main

import (
	"context"
	"fmt"
	"slices"
	"time"
)

func (d Decision) unacknowledged() []string {
	var pending []string
	if d.Answer != "" {
		for _, role := range d.Recipients {
			if _, ok := d.Acknowledged[role]; !ok {
				pending = append(pending, role)
			}
		}
	}
	return pending
}

func (j *Run) acknowledge(ctx context.Context, role string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return j.editDecisions(ctx, func(ds *[]Decision) error {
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

func (j *Run) confirmSharedDecisions(ctx context.Context) error {
	for {
		ds, e := j.readDecisions()
		if e != nil {
			return e
		}
		waiting := map[string]bool{}
		for _, d := range ds {
			for _, role := range d.unacknowledged() {
				waiting[role] = true
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if e = j.enterPhase("confirming decisions"); e != nil {
			return e
		}
		if waiting["designer"] && j.Plan.Design != "" {
			if e = j.requestDesign(ctx, true); e != nil {
				return e
			}
			delete(waiting, "designer")
		}
		for i, t := range j.Plan.Tasks {
			role := workerRole(i)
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

func (j Target) recheckWorker(ctx context.Context, role string, t Task) error {
	dir, e := j.workerTree(ctx, role, j.Candidate)
	if e != nil {
		return e
	}
	status, e := git(ctx, dir, "status", "--porcelain")
	if e != nil {
		return e
	}
	if status != "" {
		dir, e = j.newTree(ctx, role, j.Candidate)
		if e != nil {
			return e
		}
	}
	assignment := "Recheck completed work on this integrated revision against the shared Chef decisions. Original scope: " + t.Task + ". Change only what those decisions require. A no-change PASS is valid with specific evidence of compliance."
	ids, e := j.implementBesideSiblings(ctx, dir, role, t.Agent, assignment, j.candidateHeads())
	if e != nil {
		return e
	}
	next, e := commitRecheck(ctx, dir, j.Candidate)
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

func commitRecheck(ctx context.Context, dir, base string) (string, error) {
	status, e := git(ctx, dir, "status", "--porcelain")
	if e != nil {
		return "", e
	}
	if status == "" {
		return base, requirePristine(ctx, dir, base)
	}
	return commitWork(ctx, dir, base, "Apply shared Chef decisions")
}
