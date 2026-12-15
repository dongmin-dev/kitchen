package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

func (run *Run) treeGroup(dir string) string {
	trees := run.path("trees")
	if dir == "" || filepath.Clean(dir) != dir {
		return ""
	}
	if filepath.Dir(dir) == trees {
		return dir
	}
	if len(run.Repositories) > 0 && filepath.Dir(filepath.Dir(dir)) == trees && run.target(filepath.Base(dir)).Repository != nil {
		return filepath.Dir(dir)
	}
	return ""
}

func (target Target) owns(dir string) bool {
	group := target.treeGroup(dir)
	return group != "" && filepath.Join(group, target.Name) == dir
}

func (target Target) removeTree(ctx context.Context, dir string, discard bool) error {
	if !target.owns(dir) {
		return fmt.Errorf("invalid checkout %q", dir)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		if err := os.Remove(dir); !os.IsNotExist(err) {
			return err
		}
		return nil
	} else if err != nil {
		return err
	}
	args := []string{"remove"}
	if discard {
		args = append(args, "--force")
	} else if _, err := git(ctx, dir, "symbolic-ref", "-q", "HEAD"); err == nil {
		return fmt.Errorf("checkout is on a named branch: %s", dir)
	}
	return target.gitWorktree(ctx, append(args, dir)...)
}

func (run *Run) removeTreeGroup(ctx context.Context, group string, discard bool) error {
	if group == "" || filepath.Dir(group) != run.path("trees") {
		return errors.New("invalid checkout group")
	}
	if err := os.RemoveAll(run.artifacts(group)); err != nil {
		return err
	}
	if run.Plan.designOnly() {
		if group != run.designDir() {
			return errors.New("unexpected Figma workspace")
		}
		return os.RemoveAll(group)
	}
	if len(run.Repositories) == 0 {
		return run.target("").removeTree(ctx, group, discard)
	}
	items, err := os.ReadDir(group)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, item := range items {
		target := run.target(item.Name())
		if target.Repository == nil || !item.IsDir() {
			errs = append(errs, fmt.Errorf("unexpected file in checkout group %q: %q", group, item.Name()))
			continue
		}
		if err := target.removeTree(ctx, filepath.Join(group, target.Name), discard); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return os.Remove(group)
}

func (run *Run) candidateHeads() map[string]string {
	heads := map[string]string{}
	for _, repo := range run.Repositories {
		heads[repo.Name] = repo.Candidate
	}
	return heads
}

func (run *Run) placeSiblings(ctx context.Context, group, owner string, heads map[string]string) error {
	if len(run.Repositories) == 0 {
		return nil
	}
	if filepath.Dir(group) != run.path("trees") {
		return errors.New("invalid workspace")
	}
	for _, target := range run.targets() {
		if target.Name == owner {
			continue
		}
		path := filepath.Join(group, target.Name)
		sha := heads[target.Name]
		if _, err := os.Lstat(path); err == nil {
			if sha != "" && requirePristine(ctx, path, sha) == nil {
				continue
			}
			if err := target.removeTree(ctx, path, false); err != nil {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if sha == "" {
			continue
		}
		if err := target.gitWorktree(ctx, "add", "--detach", path, sha); err != nil {
			return err
		}
	}
	return nil
}

func (run *Run) verifySiblings(ctx context.Context, group, owner string, heads map[string]string) error {
	for name, sha := range heads {
		if name == owner {
			continue
		}
		if run.target(name).Repository == nil || name == "" {
			return fmt.Errorf("invalid reference %q", name)
		}
		dir := filepath.Join(group, name)
		if err := requirePristine(ctx, dir, sha); err != nil {
			return fmt.Errorf("reference %q: %w", name, err)
		}
		if owner != "" {
			changes, err := git(ctx, dir, "status", "--porcelain")
			if err != nil {
				return err
			}
			if changes != "" {
				return fmt.Errorf("unexpected changes in reference %q", name)
			}
		}
	}
	return nil
}

func (target Target) scopeNote(heads map[string]string) string {
	if target.Name == "" {
		return ""
	}
	names := []string{}
	for _, repo := range target.Repositories {
		if repo.Name != target.Name && heads[repo.Name] != "" {
			names = append(names, "../"+repo.Name)
		}
	}
	return fmt.Sprintf("Assigned repository: %s. Paths in your task are relative to this checkout. Available read-only sibling checkouts: %s. Use only these committed snapshots for cross-repository references. Never edit them or seek out the user's working copies.\n", toJSON(target.Name), toJSON(names))
}

func (target Target) implementBesideSiblings(ctx context.Context, dir, role string, provider Provider, instructions string, heads map[string]string) ([]string, error) {
	group := filepath.Dir(dir)
	if err := target.placeSiblings(ctx, group, target.Name, heads); err != nil {
		return nil, err
	}
	ids, err := target.implement(ctx, dir, role, provider, target.scopeNote(heads)+instructions, heads)
	if err != nil {
		return nil, err
	}
	return ids, target.verifySiblings(ctx, group, target.Name, heads)
}

const maxTasks = 32
const everyTask = -1

type TaskSet uint32

func (set TaskSet) has(task int) bool             { return set&(1<<task) != 0 }
func (set TaskSet) with(task int) TaskSet         { return set | 1<<task }
func (set TaskSet) without(other TaskSet) TaskSet { return set &^ other }

func (run *Run) transitiveDependencies() []TaskSet {
	dependencies := make([]TaskSet, len(run.Plan.Tasks))
	for index, task := range run.Plan.Tasks {
		for _, earlier := range task.After {
			dependencies[index] |= dependencies[earlier-1].with(earlier - 1)
		}
	}
	return dependencies
}

func (run *Run) taskInputs(consumer int) map[string][]string {
	dependencies := run.transitiveDependencies()
	required := ^TaskSet(0)
	if consumer != everyTask {
		required = dependencies[consumer]
	}
	containedInLaterCommit := map[string]TaskSet{}
	for index, task := range run.Plan.Tasks {
		if required.has(index) {
			containedInLaterCommit[task.Repo] |= dependencies[index]
		}
	}
	inputs := map[string][]string{}
	for index, task := range run.Plan.Tasks {
		if required.without(containedInLaterCommit[task.Repo]).has(index) {
			inputs[task.Repo] = append(inputs[task.Repo], run.TaskCommits[index])
		}
	}
	return inputs
}

func (target Target) siblingHeads(ctx context.Context, inputs map[string][]string) (map[string]string, error) {
	heads := map[string]string{}
	for _, peer := range target.targets() {
		if peer.ReadOnly {
			heads[peer.Name] = peer.Base
			continue
		}
		commits := inputs[peer.Name]
		if peer.Name == target.Name || len(commits) == 0 {
			continue
		}
		sha, err := peer.mergeCommits(ctx, commits)
		if err != nil {
			return nil, fmt.Errorf("%s%w", peer.label(), err)
		}
		heads[peer.Name] = sha
	}
	return heads, nil
}

func (run *Run) integrate(ctx context.Context) error {
	inputs := run.taskInputs(everyTask)
	for _, target := range run.targets() {
		if target.Candidate != "" {
			continue
		}
		sha, err := target.mergeCommits(ctx, inputs[target.Name])
		if err != nil {
			return fmt.Errorf("%s%w", target.label(), err)
		}
		target.Candidate = sha
	}
	return nil
}

func (run *Run) roleLabel(role string) string {
	if len(run.Repositories) == 0 {
		return ""
	}
	if i, ok := run.workerIndex(role); ok {
		return run.target(run.Plan.Tasks[i].Repo).label()
	}
	return ""
}
