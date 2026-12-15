package main

import (
	"context"
	"fmt"
	"slices"
	"time"
)

func (decision Decision) unacknowledged() []string {
	var pending []string
	if decision.Answer != "" {
		for _, role := range decision.Recipients {
			if _, ok := decision.Acknowledged[role]; !ok {
				pending = append(pending, role)
			}
		}
	}
	return pending
}

func (run *Run) acknowledge(ctx context.Context, role string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return run.editDecisions(ctx, func(decisions *[]Decision) error {
		now := time.Now()
		for i := range *decisions {
			decision := &(*decisions)[i]
			if !slices.Contains(ids, decision.ID) {
				continue
			}
			if decision.Acknowledged == nil {
				decision.Acknowledged = make(map[string]time.Time)
			}
			if _, ok := decision.Acknowledged[role]; !ok {
				decision.Acknowledged[role] = now
			}
		}
		return nil
	})
}

func (run *Run) confirmSharedDecisions(ctx context.Context) error {
	for {
		decisions, err := run.readDecisions()
		if err != nil {
			return err
		}
		waiting := map[string]bool{}
		for _, decision := range decisions {
			for _, role := range decision.unacknowledged() {
				waiting[role] = true
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if err = run.enterPhase(phaseConfirmingDecisions); err != nil {
			return err
		}
		if waiting[designerRole] && run.Plan.Design != "" {
			if err = run.requestDesign(ctx, true); err != nil {
				return err
			}
			delete(waiting, designerRole)
		}
		for i, task := range run.Plan.Tasks {
			role := workerRole(i)
			if !waiting[role] {
				continue
			}
			if err = run.target(task.Repo).recheckWorker(ctx, role, task); err != nil {
				return err
			}
			delete(waiting, role)
			run.trimWorkers(ctx, false)
		}
		if len(waiting) > 0 {
			return fmt.Errorf("unknown decision recipients: %v", waiting)
		}
	}
}

func (target Target) recheckWorker(ctx context.Context, role string, task Task) error {
	dir, err := target.workerTree(ctx, role, target.Candidate)
	if err != nil {
		return err
	}
	status, err := git(ctx, dir, "status", "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		dir, err = target.newTree(ctx, role, target.Candidate)
		if err != nil {
			return err
		}
	}
	instructions := "Recheck completed work on this integrated revision against the shared Chef decisions. Original scope: " + task.Task + ". Change only what those decisions require. A no-change PASS is valid with specific evidence of compliance."
	ids, err := target.implementBesideSiblings(ctx, dir, role, task.Agent, instructions, target.candidateHeads())
	if err != nil {
		return err
	}
	next, err := commitRecheck(ctx, dir, target.Candidate)
	if err != nil {
		return err
	}
	if next != target.Candidate {
		target.Candidate = next
		if err = target.checkpoint(ctx); err != nil {
			return err
		}
	}
	return target.acknowledge(ctx, role, ids)
}

func commitRecheck(ctx context.Context, dir, base string) (string, error) {
	status, err := git(ctx, dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if status == "" {
		return base, requirePristine(ctx, dir, base)
	}
	return commitWork(ctx, dir, base, "Apply shared Chef decisions")
}
