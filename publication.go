package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func (j *Run) updateBase(ctx context.Context) (bool, error) {
	changed := false
	for _, r := range j.targets() {
		updated, e := r.updateBase(ctx)
		if e != nil {
			return false, fmt.Errorf("%s%w", r.label(), e)
		}
		changed = changed || updated
	}
	if changed {
		j.BaseUpdates++
	}
	return changed, nil
}

func (r Target) needsPush(ctx context.Context) (bool, error) {
	id, e := originID(ctx, r.Dir)
	if e != nil {
		return false, e
	}
	if id != r.Origin {
		return false, errors.New("origin changed, publication stopped")
	}
	refs, e := remoteHeads(ctx, r.Dir, "refs/heads/"+r.resultBranch())
	if e != nil {
		return false, e
	}
	if refs.branch != r.BaseRef || refs.base != r.Base {
		return false, errors.New("default branch advanced after verification, publication stopped")
	}
	if r.ReadOnly {
		return false, nil
	}
	if refs.result == "" && !r.Published {
		return true, nil
	}
	if refs.result != r.Candidate {
		return false, errors.New("remote result branch changed, refusing to overwrite")
	}
	return false, nil
}

func (r Target) preflight(ctx context.Context) (string, error) {
	if r.Candidate == "" || (!r.ReadOnly && r.Saved != r.Candidate) {
		return "", errors.New("missing verified revision")
	}
	if !r.ReadOnly {
		changes, e := git(ctx, r.Dir, "diff", "--name-only", r.Base, r.Candidate)
		if e != nil {
			return "", e
		}
		if changes == "" {
			return "", errors.New("no remaining diff against the base")
		}
		ref := "refs/heads/" + r.resultBranch()
		current, e := git(ctx, r.Dir, "for-each-ref", "--format=%(objectname)", ref)
		if e != nil {
			return "", e
		}
		if current != r.Candidate && (current != "" || r.Published) {
			return "", errors.New("local result branch changed, refusing to overwrite")
		}
	}
	if r.Config.Local {
		return "", nil
	}
	if _, e := r.needsPush(ctx); e != nil {
		return "", e
	}
	if r.ReadOnly {
		return "", nil
	}
	return r.pushRepository(ctx)
}

func (j *Run) publish(ctx context.Context) error {
	if err := j.checkProject(ctx); err != nil {
		return err
	}
	names := map[string]string{}
	destinations := map[string]bool{}
	for _, r := range j.targets() {
		name, e := r.preflight(ctx)
		if e != nil {
			return fmt.Errorf("%s%w", r.label(), e)
		}
		if name != "" {
			key := strings.ToLower(name)
			if destinations[key] {
				return errors.New("duplicate GitHub publication target")
			}
			destinations[key] = true
			names[r.Name] = name
		}
	}
	j.Releasing = true
	if e := j.enterPhase("publishing"); e != nil {
		return e
	}
	for _, r := range j.targets() {
		if r.ReadOnly || r.Published {
			continue
		}
		if e := r.publish(ctx, names[r.Name]); e != nil {
			return fmt.Errorf("%s%w", r.label(), e)
		}
		r.Published = true
		if e := saveJSON(j.path("run.json"), j); e != nil {
			return e
		}
	}
	j.trimWorkers(ctx, true)
	if err := j.retryDeletes(ctx); err != nil {
		fmt.Println("Codex cleanup pending:", err)
	}
	for _, r := range j.targets() {
		r.dropPins(ctx)
	}
	return nil
}
