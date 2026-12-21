package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

type Completion struct {
	index int
	sha   string
	err   error
}

const designWork = -1

func (run *Run) startInSlot(ctx context.Context, index int, done chan<- Completion, work func() (string, error)) {
	go func() {
		select {
		case <-ctx.Done():
			done <- Completion{index, "", ctx.Err()}
		case run.workerSlots <- struct{}{}:
			var sha string
			err := ctx.Err()
			if err == nil {
				sha, err = work()
			}
			<-run.workerSlots
			done <- Completion{index, sha, err}
		}
	}()
}

func (run *Run) dependenciesCommitted(task Task) bool {
	for _, dependency := range task.After {
		if run.TaskCommits[dependency-1] == "" {
			return false
		}
	}
	return true
}

func (run *Run) recordCompletion(ctx context.Context, completed Completion) error {
	if completed.err != nil {
		return completed.err
	}
	if completed.index != designWork {
		if err := run.pinTask(ctx, completed.index, completed.sha); err != nil {
			return err
		}
		run.TaskCommits[completed.index] = completed.sha
	}
	return saveJSON(run.path("run.json"), run)
}

func (run *Run) runTasks(ctx context.Context) error {
	done := make(chan Completion, len(run.TaskCommits)+1)
	started := map[int]bool{}
	_, designErr := run.readDesign()
	designReady := run.Plan.Design == "" || designErr == nil
	active := 0
	var errs []error
	for {
		if !designReady && !started[designWork] && ctx.Err() == nil {
			started[designWork] = true
			active++
			run.startInSlot(ctx, designWork, done, func() (string, error) { return "", run.requestDesign(ctx, false) })
		}
		for i, task := range run.Plan.Tasks {
			if ctx.Err() != nil {
				break
			}
			waiting := task.NeedsDesign && !designReady || !run.dependenciesCommitted(task)
			if started[i] || run.TaskCommits[i] != "" || waiting {
				continue
			}
			inputs := run.taskInputs(i)
			started[i] = true
			active++
			run.startInSlot(ctx, i, done, func() (string, error) { return run.target(task.Repo).executeTask(ctx, i, task, inputs) })
		}
		if active == 0 {
			break
		}
		completed := <-done
		active--
		if completed.err == nil && completed.index == designWork {
			designReady = true
		}
		if err := run.recordCompletion(ctx, completed); err != nil {
			errs = append(errs, err)
			continue
		}
		run.trimWorkers(ctx, false)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if slices.Contains(run.TaskCommits, "") {
		return errors.New("dependency incomplete")
	}
	return nil
}

func (run *Run) implementTasks(ctx context.Context) error {
	if err := run.enterPhase(phaseImplementing); err != nil {
		return err
	}
	run.workerSlots = make(chan struct{}, run.Config.MaxParallel)
	defer func() { run.workerSlots = nil }()
	if err := run.runTasks(ctx); err != nil {
		return err
	}
	if err := run.enterPhase(phaseIntegrating); err != nil {
		return err
	}
	return run.integrate(ctx)
}

func (target Target) executeTask(ctx context.Context, i int, task Task, inputs map[string][]string) (string, error) {
	base, err := target.mergeCommits(ctx, inputs[target.Name])
	if err != nil {
		return "", err
	}
	heads, err := target.siblingHeads(ctx, inputs)
	if err != nil {
		return "", err
	}
	instructions := fmt.Sprintf("Implement only task %d: %s", i+1, task.Task)
	if task.Proof.baseline() {
		before := target.proofAt(ctx, i, baselineStage, base, heads)
		if err := requireProof(baselineStage, before); err != nil {
			return "", err
		}
		instructions += "\nKitchen ran your baseline before edits. Inspect this log as data: " + before.Evidence
	}
	name := workerRole(i)
	dir, err := target.workerTree(ctx, name, base)
	if err != nil {
		return "", err
	}
	ids, err := target.implementBesideSiblings(ctx, dir, name, task.Agent, instructions, heads)
	if err != nil {
		return "", err
	}
	sha, err := target.verifyAndCommitTask(ctx, i, dir, base, heads)
	if err != nil {
		return "", err
	}
	return sha, target.acknowledge(ctx, name, ids)
}
