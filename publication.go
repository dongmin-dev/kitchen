package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func (run *Run) updateBase(ctx context.Context) (bool, error) {
	changed := false
	for _, target := range run.targets() {
		updated, err := target.updateBase(ctx)
		if err != nil {
			return false, fmt.Errorf("%s%w", target.label(), err)
		}
		changed = changed || updated
	}
	if changed {
		run.BaseUpdates++
	}
	return changed, nil
}

func (target Target) needsPush(ctx context.Context) (bool, error) {
	id, err := originID(ctx, target.Dir)
	if err != nil {
		return false, err
	}
	if id != target.Origin {
		return false, errors.New("origin changed, publication stopped")
	}
	refs, err := remoteHeads(ctx, target.Dir, "refs/heads/"+target.resultBranch())
	if err != nil {
		return false, err
	}
	if refs.branch != target.BaseRef || refs.base != target.Base {
		return false, errors.New("default branch advanced after verification, publication stopped")
	}
	if target.ReadOnly {
		return false, nil
	}
	if refs.result == "" && !target.Published {
		return true, nil
	}
	if refs.result != target.Candidate {
		return false, errors.New("remote result branch changed, refusing to overwrite")
	}
	return false, nil
}

func (target Target) preflight(ctx context.Context) (string, error) {
	if target.Candidate == "" || (!target.ReadOnly && target.Saved != target.Candidate) {
		return "", errors.New("missing verified revision")
	}
	if !target.ReadOnly {
		changes, err := git(ctx, target.Dir, "diff", "--name-only", target.Base, target.Candidate)
		if err != nil {
			return "", err
		}
		if changes == "" {
			return "", errors.New("no remaining diff against the base")
		}
		ref := "refs/heads/" + target.resultBranch()
		current, err := git(ctx, target.Dir, "for-each-ref", "--format=%(objectname)", ref)
		if err != nil {
			return "", err
		}
		if current != target.Candidate && (current != "" || target.Published) {
			return "", errors.New("local result branch changed, refusing to overwrite")
		}
	}
	if target.Config.Local {
		return "", nil
	}
	if _, err := target.needsPush(ctx); err != nil {
		return "", err
	}
	if target.ReadOnly {
		return "", nil
	}
	return target.pushRepository(ctx)
}

func (run *Run) publish(ctx context.Context) error {
	if err := run.checkProject(ctx); err != nil {
		return err
	}
	names := map[string]string{}
	destinations := map[string]bool{}
	for _, target := range run.targets() {
		name, err := target.preflight(ctx)
		if err != nil {
			return fmt.Errorf("%s%w", target.label(), err)
		}
		if name != "" {
			key := strings.ToLower(name)
			if destinations[key] {
				return errors.New("duplicate GitHub publication target")
			}
			destinations[key] = true
			names[target.Name] = name
		}
	}
	run.Releasing = true
	if err := run.enterPhase(phasePublishing); err != nil {
		return err
	}
	for _, target := range run.targets() {
		if target.ReadOnly || target.Published {
			continue
		}
		if err := target.publish(ctx, names[target.Name]); err != nil {
			return fmt.Errorf("%s%w", target.label(), err)
		}
		target.Published = true
		if err := saveJSON(run.path("run.json"), run); err != nil {
			return err
		}
	}
	run.trimWorkers(ctx, true)
	if err := run.retryDeletes(ctx); err != nil {
		fmt.Println("Codex cleanup pending:", err)
	}
	for _, target := range run.targets() {
		target.dropPins(ctx)
	}
	return nil
}
